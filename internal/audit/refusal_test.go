package audit

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stacklok/toolhive-core/audit"
	"github.com/stacklok/toolhive-core/audit/audittest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
)

// refusalChain serves requests as the server does: the request id, the
// refusal middleware, authentication (a user named by X-Test-User, or a
// missing-token refusal), the audit middleware, and a role check that
// refuses every caller.
func refusalChain(auditRec *Recorder) http.Handler {
	authenticate := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			user := r.Header.Get("X-Test-User")
			if user == "" {
				MarkAuthenticationRefusal(r.Context(), ReasonMissingToken, audit.Target{})
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, asUser(r, user))
		})
	}
	forbid := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		MarkAuthorizationRefusal(r.Context(), ReasonForbidden, audit.Target{})
		w.WriteHeader(http.StatusForbidden)
	})
	cfg := enabledConfig()
	return RequestIDMiddleware(RefusalMiddleware(cfg, auditRec)(authenticate(Middleware(cfg, auditRec)(forbid))))
}

func refusalRequest(user string) *http.Request {
	req := httptest.NewRequest(http.MethodDelete, "/v1/sources/s", nil)
	if user != "" {
		req.Header.Set("X-Test-User", user)
	}
	return req
}

func TestAuditRefusals_AnonymousFloodBounded(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	auditRec := newTestRecorder(&buf)
	handler := refusalChain(auditRec)
	for range 150 {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, refusalRequest(""))
		require.Equal(t, http.StatusUnauthorized, rec.Code)
	}
	require.NoError(t, auditRec.Close())

	lines := readJSONBuffer(t, &buf)
	assert.LessOrEqual(t, len(lines), audit.AnonymousRefusalBudget, "at most 100 lines, the summary included")
	summary := lines[len(lines)-1]
	assert.Equal(t, audit.RefusalOverflowEventType, summary["type"])
	extra := summary["metadata"].(map[string]any)["extra"].(map[string]any)
	assert.EqualValues(t, 150-(len(lines)-1), extra["suppressed"], "the summary counts every refusal not written")
	for _, line := range lines[:len(lines)-1] {
		assert.Equal(t, EventRequestAuthenticate, line["type"])
	}
	audittest.NewChecker().AssertConforms(t, buf.Bytes())
}

func TestAuditRefusals_AuthenticatedOncePerKey(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	auditRec := newTestRecorder(&buf)
	handler := refusalChain(auditRec)
	for range 5 {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, refusalRequest("alice"))
		require.Equal(t, http.StatusForbidden, rec.Code)
	}
	assert.Len(t, readJSONBuffer(t, &buf), 1, "the first refusal for a key is written")

	require.NoError(t, auditRec.Close())
	lines := readJSONBuffer(t, &buf)
	require.Len(t, lines, 2)
	for _, line := range lines {
		assert.Equal(t, EventRequestAuthorize, line["type"])
		assert.Equal(t, "denied", line["outcome"])
		assert.Equal(t, "alice", line["subjects"].(map[string]any)["user_id"])
		assert.Equal(t, "forbidden", line["metadata"].(map[string]any)["extra"].(map[string]any)["reason"])
	}
	assert.EqualValues(t, 4, lines[1]["metadata"].(map[string]any)["extra"].(map[string]any)["suppressed"])
	audittest.NewChecker().AssertConforms(t, buf.Bytes())
}

func TestAuditMiddleware_UnmarkedForbiddenNotLimited(t *testing.T) {
	t.Parallel()

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })

	var buf bytes.Buffer
	auditRec := NewRecorder(newTestLogger(&buf), mp)
	info := &RouteInfo{EventType: EventSourceDelete, Target: map[string]string{
		"method": http.MethodDelete, "path": "/v1/sources/s", "resource_type": ResourceTypeSource, "resource_name": "s",
	}}
	// The handler reached the store, which refused the caller.
	handler := RefusalMiddleware(enabledConfig(), auditRec)(Middleware(enabledConfig(), auditRec)(withRouteInfo(info,
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }))))
	for range 5 {
		handler.ServeHTTP(httptest.NewRecorder(), asUser(httptest.NewRequest(http.MethodDelete, "/v1/sources/s", nil), "alice"))
	}
	require.NoError(t, auditRec.Close())

	lines := readJSONBuffer(t, &buf)
	require.Len(t, lines, 5, "every one is recorded")
	for _, line := range lines {
		assert.Equal(t, EventSourceDelete, line["type"])
		assert.Equal(t, "denied", line["outcome"])
		extra := line["metadata"].(map[string]any)["extra"].(map[string]any)
		assert.Equal(t, "forbidden", extra["reason"])
		assert.NotContains(t, extra, "suppressed")
	}
	assert.Zero(t, counterTotal(t, reader, audit.RefusalsMetricName), "a normal event is not a refusal")
}

func TestAuditRefusals_Counted(t *testing.T) {
	t.Parallel()

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })

	var buf bytes.Buffer
	auditRec := NewRecorder(newTestLogger(&buf), mp)
	handler := refusalChain(auditRec)
	for range 5 {
		handler.ServeHTTP(httptest.NewRecorder(), refusalRequest("alice"))
	}
	for range 120 {
		handler.ServeHTTP(httptest.NewRecorder(), refusalRequest(""))
	}
	require.NoError(t, auditRec.Close())

	assert.Equal(t, int64(125), counterTotal(t, reader, audit.RefusalsMetricName),
		"each refusal is counted, the suppressed ones included")
}

func TestAuditEnricher_AnonymousRefusalHasNoCallerKeys(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	auditRec := newTestRecorder(&buf)
	// A verified caller whose identity a later check could not use.
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		RecordActorFallback(r.Context(), "sub")
		RecordPolicyDecision(r.Context(), "authenticated:abc", "sha256:feed")
		MarkAuthenticationRefusal(r.Context(), ReasonInvalidToken, audit.Target{Type: "sources.read", ID: "catalog"})
		w.WriteHeader(http.StatusUnauthorized)
	})
	cfg := enabledConfig()
	handler := RefusalMiddleware(cfg, auditRec)(Middleware(cfg, auditRec)(inner))
	handler.ServeHTTP(httptest.NewRecorder(), asUser(httptest.NewRequest(http.MethodGet, "/v1/sources", nil), "alice"))
	require.NoError(t, auditRec.Close())

	event := decodeLine(t, &buf)
	assert.Equal(t, EventRequestAuthenticate, event["type"])
	assert.Equal(t, map[string]any{"principal_kind": "anonymous"}, event["subjects"],
		"an anonymous refusal carries none of the verified caller's keys")
	assert.Equal(t, "sha256:feed", event["metadata"].(map[string]any)["extra"].(map[string]any)["policy_revision"])
}
