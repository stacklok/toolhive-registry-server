package auth

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	coreaudit "github.com/stacklok/toolhive-core/audit"
	thvauth "github.com/stacklok/toolhive/pkg/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.uber.org/mock/gomock"

	auditmw "github.com/stacklok/toolhive-registry-server/internal/audit"
	"github.com/stacklok/toolhive-registry-server/internal/auth/mocks"
	"github.com/stacklok/toolhive-registry-server/internal/config"
)

// audited wraps inner in the audit middlewares as the server installs them:
// the refusal middleware outside it, the audit middleware inside. inner is
// wrapped with authenticate, and the audited route records a source.read. It
// returns the handler and a function that returns the audit lines.
func audited(
	t *testing.T, authenticate func(http.Handler) http.Handler, inner http.Handler,
) (http.Handler, func() []map[string]any) {
	t.Helper()
	return auditedWithMeter(t, authenticate, inner, nil)
}

// auditedWithMeter is audited, with the recorder's counters on mp.
func auditedWithMeter(
	t *testing.T, authenticate func(http.Handler) http.Handler, inner http.Handler, mp metric.MeterProvider,
) (http.Handler, func() []map[string]any) {
	t.Helper()
	logFile := filepath.Join(t.TempDir(), "audit.log")
	cfg := &config.AuditConfig{Enabled: true, LogFile: logFile}
	logger, err := auditmw.NewLogger(slog.DiscardHandler, cfg, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = logger.Close() })
	rec := auditmw.NewRecorder(logger, mp)

	route := auditmw.Audited(auditmw.EventSourceRead, auditmw.ResourceTypeSource, "", inner.ServeHTTP)
	handler := auditmw.RequestIDMiddleware(auditmw.RefusalMiddleware(cfg, rec)(authenticate(auditmw.Middleware(cfg, rec)(route))))
	return handler, func() []map[string]any {
		require.NoError(t, rec.Close())
		require.NoError(t, logger.Close())
		data, err := os.ReadFile(logFile) //nolint:gosec // path is test-controlled
		require.NoError(t, err)
		var lines []map[string]any
		scanner := bufio.NewScanner(bytes.NewReader(data))
		for scanner.Scan() {
			var line map[string]any
			require.NoError(t, json.Unmarshal(scanner.Bytes(), &line), scanner.Text())
			lines = append(lines, line)
		}
		return lines
	}
}

// providerMiddleware returns the authentication middleware over one provider
// whose validator returns claims for "Bearer good" and fails any other token.
func providerMiddleware(t *testing.T, claims jwt.MapClaims) func(http.Handler) http.Handler {
	t.Helper()
	validator := mocks.NewMocktokenValidatorInterface(gomock.NewController(t))
	validator.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, token string) (jwt.MapClaims, error) {
			if token != "good" {
				return nil, errors.New("validation failed")
			}
			return claims, nil
		}).AnyTimes()
	m, err := newMultiProviderMiddleware(context.Background(), singleProviderConfig(), "", "",
		func(context.Context, thvauth.TokenValidatorConfig) (tokenValidatorInterface, error) {
			return validator, nil
		})
	require.NoError(t, err)
	return m.Middleware
}

func okHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
}

func eventExtra(line map[string]any) map[string]any {
	return line["metadata"].(map[string]any)["extra"].(map[string]any)
}

func TestMultiProviderMiddleware_MarksRefusals(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		authHeader string
		wantReason string
	}{
		{name: "no authorization header", wantReason: auditmw.ReasonMissingToken},
		{name: "malformed authorization header", authHeader: "Basic xyz", wantReason: auditmw.ReasonInvalidToken},
		{name: "token that fails validation", authHeader: "Bearer bad", wantReason: auditmw.ReasonInvalidToken},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			handler, lines := audited(t, providerMiddleware(t, nil), okHandler())

			req := httptest.NewRequest(http.MethodGet, "/v1/sources/s", nil)
			if tt.authHeader != "" {
				req.Header.Set("Authorization", tt.authHeader)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			require.Equal(t, http.StatusUnauthorized, rec.Code)

			logged := lines()
			require.Len(t, logged, 1)
			assert.Equal(t, auditmw.EventRequestAuthenticate, logged[0]["type"])
			assert.Equal(t, map[string]any{"principal_kind": "anonymous"}, logged[0]["subjects"])
			assert.Equal(t, tt.wantReason, eventExtra(logged[0])["reason"])
		})
	}
}

func TestRequireRole_MarksRefusal(t *testing.T) {
	t.Parallel()

	authzCfg := &config.AuthzConfig{Roles: config.RolesConfig{ManageSources: []map[string]any{{"role": "editor"}}}}
	claims := jwt.MapClaims{"iss": "https://issuer.example.com", "sub": "user-1"}
	authenticate := func(next http.Handler) http.Handler {
		return providerMiddleware(t, claims)(ResolveRolesMiddleware(authzCfg)(RequireRole(RoleManageSources, authzCfg)(next)))
	}
	handler, lines := audited(t, authenticate, okHandler())

	req := httptest.NewRequest(http.MethodGet, "/v1/sources/s", nil)
	req.Header.Set("Authorization", "Bearer good")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusForbidden, rec.Code)

	logged := lines()
	require.Len(t, logged, 1, "the refusal replaces the request event")
	assert.Equal(t, auditmw.EventRequestAuthorize, logged[0]["type"])
	assert.Equal(t, "user-1", logged[0]["subjects"].(map[string]any)["user_id"])
	assert.Equal(t, auditmw.ReasonForbidden, eventExtra(logged[0])["reason"])
	assert.Equal(t, "GET /v1/sources/s", logged[0]["target"].(map[string]any)["id"])
}

// configuredMiddleware returns the authentication middleware NewAuthMiddleware
// builds for one provider with subjectClaim, whose validator returns claims
// for any token.
func configuredMiddleware(t *testing.T, subjectClaim *string, claims jwt.MapClaims) func(http.Handler) http.Handler {
	t.Helper()
	validator := mocks.NewMocktokenValidatorInterface(gomock.NewController(t))
	validator.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(claims, nil).AnyTimes()
	cfg := &config.AuthConfig{Mode: config.AuthModeOAuth, OAuth: &config.OAuthConfig{
		ResourceURL: "https://registry.example.com",
		Providers: []config.OAuthProviderConfig{{
			Name: "idp", IssuerURL: "https://idp.example.com", Audience: "registry", SubjectClaim: subjectClaim,
		}},
	}}
	mw, _, err := NewAuthMiddleware(context.Background(), cfg,
		func(context.Context, thvauth.TokenValidatorConfig) (tokenValidatorInterface, error) {
			return validator, nil
		})
	require.NoError(t, err)
	return mw
}

// serveAudited sends one authenticated request through authenticate and the
// audit middlewares, and returns its single audit line.
func serveAudited(t *testing.T, authenticate func(http.Handler) http.Handler) map[string]any {
	t.Helper()
	handler, lines := audited(t, authenticate, okHandler())
	req := httptest.NewRequest(http.MethodGet, "/v1/sources/s", nil)
	req.Header.Set("Authorization", "Bearer token")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "the request is served")
	logged := lines()
	require.Len(t, logged, 1)
	return logged[0]
}

func TestAuthMiddleware_SubjectClaimDefaultsToSub(t *testing.T) {
	t.Parallel()

	claims := jwt.MapClaims{"iss": "https://idp.example.com", "sub": "alice@example.com", "uid": "00u1"}
	event := serveAudited(t, configuredMiddleware(t, nil, claims))

	assert.Equal(t, map[string]any{
		"user_id": "alice@example.com", "principal_kind": "user", "issuer": "https://idp.example.com",
	}, event["subjects"], "with no subjectClaim the actor is keyed on sub")
}

func TestAuthMiddleware_MissingSubjectClaimFallsBack(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		uid  any
	}{
		{name: "missing", uid: nil},
		{name: "empty", uid: ""},
		{name: "numeric", uid: 42},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			claims := jwt.MapClaims{
				"iss": "https://idp.example.com", "sub": "0oa-client", "cid": "ci-pipeline", "name": "CI",
			}
			if tt.uid != nil {
				claims["uid"] = tt.uid
			}
			event := serveAudited(t, configuredMiddleware(t, new("uid"), claims))

			assert.Equal(t, auditmw.EventSourceRead, event["type"])
			assert.Equal(t, map[string]any{
				"user_id": "0oa-client", "principal_kind": "service_account", "issuer": "https://idp.example.com",
				"client_id": "ci-pipeline", "actor_fallback": "sub",
			}, event["subjects"])
		})
	}

	for _, tt := range []struct {
		name, claim string
	}{{"azp", "azp"}, {"cid", "cid"}, {"client_id", "client_id"}} {
		t.Run("no sub, client id in "+tt.name, func(t *testing.T) {
			t.Parallel()
			claims := jwt.MapClaims{"iss": "https://idp.example.com", tt.claim: "ci-pipeline"}
			event := serveAudited(t, configuredMiddleware(t, new("uid"), claims))
			assert.Equal(t, map[string]any{
				"user_id": "ci-pipeline", "principal_kind": "service_account", "issuer": "https://idp.example.com",
				"client_id": "ci-pipeline", "actor_fallback": tt.claim,
			}, event["subjects"])
		})
	}

	t.Run("present", func(t *testing.T) {
		t.Parallel()
		claims := jwt.MapClaims{"iss": "https://idp.example.com", "sub": "alice@example.com", "uid": "00u1", "cid": "cli"}
		event := serveAudited(t, configuredMiddleware(t, new("uid"), claims))
		assert.Equal(t, map[string]any{
			"user_id": "00u1", "principal_kind": "user", "issuer": "https://idp.example.com", "client_id": "cli",
		}, event["subjects"])
	})
}

func TestAuthMiddleware_NoIdentifierCountsNoActor(t *testing.T) {
	t.Parallel()

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })

	// A verified token with no subject claim, no sub and no client id.
	claims := jwt.MapClaims{"iss": "https://idp.example.com", "name": "Nobody"}
	handler, lines := auditedWithMeter(t, configuredMiddleware(t, nil, claims), okHandler(), mp)
	req := httptest.NewRequest(http.MethodGet, "/v1/sources/s", nil)
	req.Header.Set("Authorization", "Bearer token")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code, "the request is served")
	assert.Empty(t, lines(), "no event can be built without an actor")
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	var noActor int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != coreaudit.EventErrorsMetricName {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				if reason, _ := dp.Attributes.Value("reason"); reason.AsString() == "no_actor" {
					noActor += dp.Value
				}
			}
		}
	}
	assert.Equal(t, int64(1), noActor, "the missing actor is counted as a builder error")
}
