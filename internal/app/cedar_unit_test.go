package app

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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	auditmw "github.com/stacklok/toolhive-registry-server/internal/audit"
	"github.com/stacklok/toolhive-registry-server/internal/auth"
	"github.com/stacklok/toolhive-registry-server/internal/config"
	"github.com/stacklok/toolhive-registry-server/pkg/registry/cedar"
	"github.com/stacklok/toolhive-registry-server/pkg/registry/persistence"
)

func TestCedarIdentity(t *testing.T) {
	t.Parallel()

	anonymousCtx := func() context.Context {
		var ctx context.Context
		admit := auth.WithAnonymousAdmission(func(h http.Handler) http.Handler { return h }, config.AuthModeAnonymous, true)
		admit(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { ctx = r.Context() })).
			ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
		return ctx
	}

	tests := []struct {
		name   string
		ctx    context.Context
		want   cedar.Identity
		wantOK bool
	}{
		{
			name:   "anonymous admission is the anonymous principal",
			ctx:    anonymousCtx(),
			want:   cedar.Identity{Anonymous: true},
			wantOK: true,
		},
		{
			name: "verified token claims become issuer, subject and claims",
			ctx: auth.ContextWithClaims(context.Background(),
				jwt.MapClaims{"iss": "https://idp.example.com", "sub": "alice", "groups": []any{"admins"}}),
			want: cedar.Identity{Issuer: "https://idp.example.com", Subject: "alice",
				Claims: map[string]any{"iss": "https://idp.example.com", "sub": "alice", "groups": []any{"admins"}}},
			wantOK: true,
		},
		{
			name: "non-string issuer and subject are left empty for the authorizer to reject",
			ctx:  auth.ContextWithClaims(context.Background(), jwt.MapClaims{"iss": 1, "sub": true}),
			want: cedar.Identity{Claims: map[string]any{"iss": 1, "sub": true}}, wantOK: true,
		},
		{
			name: "no authentication ran",
			ctx:  context.Background(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequest(http.MethodGet, "/registry/main/v0.1/servers", nil).WithContext(tt.ctx)
			got, ok := cedarIdentity(req)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

// decisionServer serves requests through the audit middlewares, with the
// caller's actor taken from X-Test-User, to a handler that reports the
// Decision decide returns with auditDecision and answers as the authorizer
// would. It returns the handler and a function that closes the recorder and
// returns the audit lines.
func decisionServer(t *testing.T, decide func(*http.Request) cedar.Decision) (http.Handler, func() []map[string]any) {
	t.Helper()
	logFile := filepath.Join(t.TempDir(), "audit.log")
	cfg := &config.AuditConfig{Enabled: true, LogFile: logFile}
	logger, err := auditmw.NewLogger(slog.DiscardHandler, cfg, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = logger.Close() })
	rec := auditmw.NewRecorder(logger, nil)

	authorize := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d := decide(r)
		auditDecision(r, d)
		switch {
		case errors.Is(d.Err, cedar.ErrAuthenticationRequired), errors.Is(d.Err, cedar.ErrInvalidIdentity):
			w.WriteHeader(http.StatusUnauthorized)
		case d.Err != nil:
			w.WriteHeader(http.StatusServiceUnavailable)
		case !d.Allowed:
			w.WriteHeader(http.StatusForbidden)
		default:
			w.WriteHeader(http.StatusOK)
		}
	})
	route := auditmw.Audited(auditmw.EventSourceUpdate, auditmw.ResourceTypeSource, "", authorize)
	authenticate := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if user := r.Header.Get("X-Test-User"); user != "" {
				claims := jwt.MapClaims{"iss": "https://idp.example.com", "sub": user}
				r = r.WithContext(auth.ContextWithVerifiedClaims(r.Context(), claims, "sub"))
			}
			next.ServeHTTP(w, r)
		})
	}
	handler := auditmw.RequestIDMiddleware(
		auditmw.RefusalMiddleware(cfg, rec)(authenticate(auditmw.Middleware(cfg, rec)(route))))
	return handler, func() []map[string]any {
		require.NoError(t, rec.Close())
		require.NoError(t, logger.Close())
		return readJSONLines(t, logFile)
	}
}

func cedarRequest(user string) *http.Request {
	req := httptest.NewRequest(http.MethodPut, "/v1/sources/s", nil)
	if user != "" {
		req.Header.Set("X-Test-User", user)
	}
	return req
}

func TestAuditDecision(t *testing.T) {
	t.Parallel()

	const alice = `https://idp.example.com|alice`
	tests := []struct {
		name          string
		user          string
		decision      cedar.Decision
		wantType      string
		wantOutcome   string
		wantReason    any
		wantPrincipal any
		wantTarget    map[string]any
		wantAnonymous bool
	}{
		{name: "allow is the request's own event", user: "alice",
			decision: cedar.Decision{Principal: alice, Allowed: true},
			wantType: auditmw.EventSourceUpdate, wantOutcome: "success", wantPrincipal: alice},
		{name: "deny of a user is an authorization refusal", user: "alice",
			decision: cedar.Decision{Principal: alice},
			wantType: auditmw.EventRequestAuthorize, wantOutcome: "denied", wantReason: "policy_denied", wantPrincipal: alice,
			wantTarget: map[string]any{"type": "sources.write", "id": `Registry::Instance::"catalog"`}},
		{name: "deny of an anonymous caller is an authentication refusal",
			decision: cedar.Decision{Principal: cedar.AnonymousPrincipal},
			wantType: auditmw.EventRequestAuthenticate, wantOutcome: "denied", wantReason: "policy_denied",
			wantTarget: map[string]any{"type": "sources.write", "id": `Registry::Instance::"catalog"`}},
		{name: "anonymous caller on an admin action is an authentication refusal",
			decision: cedar.Decision{Principal: cedar.AnonymousPrincipal, Err: cedar.ErrAuthenticationRequired},
			wantType: auditmw.EventRequestAuthenticate, wantOutcome: "denied", wantReason: "missing_token",
			wantTarget: map[string]any{"type": "sources.write", "id": `Registry::Instance::"catalog"`}},
		{name: "unusable identity is an authentication refusal", user: "alice",
			decision: cedar.Decision{Principal: alice, Err: cedar.ErrInvalidIdentity},
			wantType: auditmw.EventRequestAuthenticate, wantOutcome: "denied", wantReason: "invalid_token",
			wantTarget: map[string]any{"type": "sources.write", "id": `Registry::Instance::"catalog"`}},
		{name: "evaluation error is the request's event with outcome error", user: "alice",
			decision: cedar.Decision{Principal: alice, Allowed: true, Err: cedar.ErrEvaluation},
			wantType: auditmw.EventSourceUpdate, wantOutcome: "error", wantPrincipal: alice},
		{name: "evaluation error for an anonymous caller is its request's event with outcome error",
			decision: cedar.Decision{Principal: cedar.AnonymousPrincipal, Err: cedar.ErrEvaluation},
			wantType: auditmw.EventSourceUpdate, wantOutcome: "error", wantAnonymous: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			handler, lines := decisionServer(t, func(*http.Request) cedar.Decision {
				d := tt.decision
				d.Action = cedar.SourcesWrite
				d.Resource = `Registry::Instance::"catalog"`
				d.Revision = "sha256:feed"
				return d
			})
			handler.ServeHTTP(httptest.NewRecorder(), cedarRequest(tt.user))

			events := lines()
			require.Len(t, events, 1, "one event per request, never a separate admission event")
			event := events[0]
			assert.Equal(t, tt.wantType, event["type"])
			assert.Equal(t, tt.wantOutcome, event["outcome"])
			assert.Equal(t, tt.wantPrincipal, event["subjects"].(map[string]any)["cedar_principal"])
			extra := event["metadata"].(map[string]any)["extra"].(map[string]any)
			assert.Equal(t, "sha256:feed", extra["policy_revision"])
			assert.Equal(t, tt.wantReason, extra["reason"])
			if tt.wantTarget != nil {
				assert.Equal(t, tt.wantTarget, event["target"])
			}
			if tt.wantAnonymous {
				assert.Equal(t, map[string]any{"principal_kind": "anonymous"}, event["subjects"])
			}
		})
	}
}

func TestAuditEnricher_CedarPrincipal(t *testing.T) {
	t.Parallel()

	engine, err := cedar.Parse([]byte(
		`permit(principal, action == Registry::Action::"metadata.read", resource) when { principal.authenticated };`))
	require.NoError(t, err)

	for _, mode := range []string{"cedar", "claims"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			var evaluated string
			authorizer, err := cedar.NewAuthorizer(engine, cedar.Options{
				Identity: cedarIdentity,
				OnDecision: func(r *http.Request, d cedar.Decision) {
					evaluated = d.Principal
					auditDecision(r, d)
				},
			})
			require.NoError(t, err)
			logFile := filepath.Join(t.TempDir(), "audit.log")
			cfg := &config.AuditConfig{Enabled: true, LogFile: logFile}
			logger, err := auditmw.NewLogger(slog.DiscardHandler, cfg, nil)
			require.NoError(t, err)
			rec := auditmw.NewRecorder(logger, nil)

			var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
			if mode == "cedar" {
				handler = authorizer.Protect(cedar.MetadataRead, handler)
			}
			route := auditmw.Audited(auditmw.EventSourceRead, auditmw.ResourceTypeSource, "", handler.ServeHTTP)
			req := httptest.NewRequest(http.MethodGet, "/v1/sources/s", nil)
			claims := jwt.MapClaims{"iss": "https://idp.example.com", "sub": "alice"}
			req = req.WithContext(auth.ContextWithVerifiedClaims(req.Context(), claims, "sub"))
			resp := httptest.NewRecorder()
			auditmw.RefusalMiddleware(cfg, rec)(auditmw.Middleware(cfg, rec)(route)).ServeHTTP(resp, req)
			require.Equal(t, http.StatusOK, resp.Code)
			require.NoError(t, rec.Close())
			require.NoError(t, logger.Close())

			events := readJSONLines(t, logFile)
			require.Len(t, events, 1)
			subjects := events[0]["subjects"].(map[string]any)
			if mode == "claims" {
				assert.NotContains(t, subjects, "cedar_principal", "outside Cedar mode there is no Cedar principal")
				return
			}
			require.NotEmpty(t, evaluated)
			assert.Equal(t, evaluated, subjects["cedar_principal"], "the principal id Cedar evaluated")
			assert.Equal(t, cedar.PrincipalID("https://idp.example.com", "alice"), subjects["cedar_principal"])
		})
	}
}

func TestAuditRefusals_CedarTargetsKeptApart(t *testing.T) {
	t.Parallel()

	handler, lines := decisionServer(t, func(r *http.Request) cedar.Decision {
		return cedar.Decision{
			Principal: `https://idp.example.com|alice`, Action: cedar.CatalogRead,
			Resource: `Registry::View::"` + r.URL.Query().Get("view") + `"`, Revision: "sha256:feed",
		}
	})
	for _, view := range []string{"secret", "private", "secret"} {
		req := cedarRequest("alice")
		req.URL.RawQuery = "view=" + view
		handler.ServeHTTP(httptest.NewRecorder(), req)
	}

	var refusals []string
	for _, event := range lines() {
		if event["type"] != auditmw.EventRequestAuthorize {
			continue
		}
		extra := event["metadata"].(map[string]any)["extra"].(map[string]any)
		if _, summary := extra["suppressed"]; summary {
			continue
		}
		refusals = append(refusals, event["target"].(map[string]any)["id"].(string))
	}
	assert.Equal(t, []string{`Registry::View::"secret"`, `Registry::View::"private"`}, refusals,
		"one refusal for each resource, the repeat suppressed")
}

// readJSONLines parses every line of a JSON-lines file.
func readJSONLines(t *testing.T, path string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // path is test-controlled
	require.NoError(t, err)
	var lines []map[string]any
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		var line map[string]any
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &line), scanner.Text())
		lines = append(lines, line)
	}
	require.NoError(t, scanner.Err())
	return lines
}

// recordingSources records the definitions that reach the wrapped backend.
type recordingSources struct {
	persistence.Sources
	created []persistence.SourceDefinition
	updated []persistence.SourceDefinition
	names   []string
}

func (r *recordingSources) CreateSource(_ context.Context, d persistence.SourceDefinition) (persistence.SourceDefinition, error) {
	r.created = append(r.created, d)
	return d, nil
}

func (r *recordingSources) UpdateSource(
	_ context.Context, name string, d persistence.SourceDefinition,
) (persistence.SourceDefinition, error) {
	r.names = append(r.names, name)
	r.updated = append(r.updated, d)
	return d, nil
}

func TestScopedSources(t *testing.T) {
	t.Parallel()
	preflightErr := errors.New("CRDs not installed")

	tests := []struct {
		name           string
		watch          string
		def            persistence.SourceDefinition
		preflightErr   error
		wantNamespaces []string
		wantErr        error
		wantPreflight  bool
	}{
		{
			name:           "kubernetes without namespaces takes the watch scope, sorted and trimmed",
			watch:          "ns-b, ns-a,ns-b",
			def:            persistence.SourceDefinition{Name: "k8s", Kubernetes: &persistence.KubernetesSpec{}},
			wantNamespaces: []string{"ns-a", "ns-b"}, wantPreflight: true,
		},
		{
			name:  "explicit namespaces win over the watch scope",
			watch: "ns-a",
			def: persistence.SourceDefinition{Name: "k8s",
				Kubernetes: &persistence.KubernetesSpec{Namespaces: []string{"team-z", "team-y", "team-z"}}},
			wantNamespaces: []string{"team-y", "team-z"}, wantPreflight: true,
		},
		{
			name:          "no watch scope and no namespaces means all namespaces",
			def:           persistence.SourceDefinition{Name: "k8s", Kubernetes: &persistence.KubernetesSpec{}},
			wantPreflight: true,
		},
		{
			name: "an empty namespace is rejected before preflight",
			def: persistence.SourceDefinition{Name: "k8s",
				Kubernetes: &persistence.KubernetesSpec{Namespaces: []string{"ns-a", " "}}},
			wantErr: persistence.ErrInvalid,
		},
		{
			name:    "an empty watch entry is rejected before preflight",
			watch:   "ns-a,,ns-b",
			def:     persistence.SourceDefinition{Name: "k8s", Kubernetes: &persistence.KubernetesSpec{}},
			wantErr: persistence.ErrInvalid,
		},
		{
			name:          "preflight failure is returned and nothing is written",
			def:           persistence.SourceDefinition{Name: "k8s", Kubernetes: &persistence.KubernetesSpec{}},
			preflightErr:  preflightErr,
			wantErr:       preflightErr,
			wantPreflight: true,
		},
		{
			name:          "non-kubernetes source is passed through after preflight",
			watch:         "ns-a",
			def:           persistence.SourceDefinition{Name: "managed", Managed: &persistence.ManagedSpec{}},
			wantPreflight: true,
		},
	}

	for _, tt := range tests {
		for _, op := range []string{"create", "update"} {
			t.Run(tt.name+"/"+op, func(t *testing.T) {
				t.Parallel()
				backend := &recordingSources{}
				var preflighted []persistence.SourceDefinition
				scoped := &scopedSources{Sources: backend, watch: tt.watch,
					preflight: func(_ context.Context, d persistence.SourceDefinition) error {
						preflighted = append(preflighted, d)
						return tt.preflightErr
					}}
				var original []string
				if tt.def.Kubernetes != nil {
					original = append([]string(nil), tt.def.Kubernetes.Namespaces...)
				}

				var err error
				if op == "create" {
					_, err = scoped.CreateSource(context.Background(), tt.def)
				} else {
					_, err = scoped.UpdateSource(context.Background(), tt.def.Name, tt.def)
				}

				if tt.def.Kubernetes != nil {
					assert.Equal(t, original, tt.def.Kubernetes.Namespaces, "the caller's definition is not mutated")
				}
				assert.Equal(t, tt.wantPreflight, len(preflighted) == 1, "preflight calls: %d", len(preflighted))
				if tt.wantErr != nil {
					require.ErrorIs(t, err, tt.wantErr)
					assert.Empty(t, backend.created)
					assert.Empty(t, backend.updated)
					return
				}
				require.NoError(t, err)
				written := backend.created
				if op == "update" {
					written = backend.updated
					assert.Equal(t, []string{tt.def.Name}, backend.names)
				} else {
					assert.Empty(t, backend.updated)
				}
				require.Len(t, written, 1)
				assert.Equal(t, preflighted[0], written[0], "preflight sees exactly what is written")
				if tt.def.Kubernetes == nil {
					assert.Nil(t, written[0].Kubernetes)
					return
				}
				require.NotNil(t, written[0].Kubernetes)
				if len(tt.wantNamespaces) == 0 {
					assert.Empty(t, written[0].Kubernetes.Namespaces, "an empty scope means all namespaces")
				} else {
					assert.Equal(t, tt.wantNamespaces, written[0].Kubernetes.Namespaces)
				}
			})
		}
	}
}

func TestAuditDecision_RouteWithoutEventType(t *testing.T) {
	t.Parallel()

	engine, err := cedar.Parse([]byte(
		`permit(principal, action == Registry::Action::"metadata.read", resource) when { principal.authenticated };`))
	require.NoError(t, err)
	authorizer, err := cedar.NewAuthorizer(engine, cedar.Options{Identity: cedarIdentity, OnDecision: auditDecision})
	require.NoError(t, err)

	logFile := filepath.Join(t.TempDir(), "audit.log")
	cfg := &config.AuditConfig{Enabled: true, LogFile: logFile}
	logger, err := auditmw.NewLogger(slog.DiscardHandler, cfg, nil)
	require.NoError(t, err)
	rec := auditmw.NewRecorder(logger, nil)

	// /openapi.json is protected by Cedar but has no audit event type.
	openAPI := authorizer.Protect(cedar.MetadataRead,
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	// The same route when the policy fails to evaluate.
	failing := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal := cedar.AnonymousPrincipal
		if _, ok := auth.ClaimsFromContext(r.Context())["sub"]; ok {
			principal = cedar.PrincipalID("https://idp.example.com", "alice")
		}
		auditDecision(r, cedar.Decision{Principal: principal, Action: cedar.MetadataRead,
			Resource: `Registry::Instance::"catalog"`, Revision: "sha256:feed", Err: cedar.ErrEvaluation})
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	anonymousAdmission := auth.WithAnonymousAdmission(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims := jwt.MapClaims{"iss": "https://idp.example.com", "sub": "alice"}
			next.ServeHTTP(w, r.WithContext(auth.ContextWithVerifiedClaims(r.Context(), claims, "sub")))
		})
	}, config.AuthModeOAuth, true)
	serve := func(route http.Handler, user bool) int {
		req := httptest.NewRequest(http.MethodGet, "/openapi.json", nil)
		if user {
			req.Header.Set("Authorization", "Bearer token")
		}
		resp := httptest.NewRecorder()
		auditmw.RefusalMiddleware(cfg, rec)(anonymousAdmission(auditmw.Middleware(cfg, rec)(route))).ServeHTTP(resp, req)
		return resp.Code
	}

	require.Equal(t, http.StatusOK, serve(openAPI, true), "allowed")
	require.Equal(t, http.StatusForbidden, serve(openAPI, false), "denied")
	require.Equal(t, http.StatusServiceUnavailable, serve(failing, true), "evaluation error, verified caller")
	require.Equal(t, http.StatusServiceUnavailable, serve(failing, false), "evaluation error, anonymous caller")
	require.NoError(t, rec.Close())
	require.NoError(t, logger.Close())

	events := readJSONLines(t, logFile)
	require.Len(t, events, 1, "only the deny is written; an allow or an evaluation error on the route writes nothing")
	assert.Equal(t, auditmw.EventRequestAuthenticate, events[0]["type"])
	assert.Equal(t, map[string]any{"type": "metadata.read", "id": `Registry::Instance::"catalog"`}, events[0]["target"])
}
