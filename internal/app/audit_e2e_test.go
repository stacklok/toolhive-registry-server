package app

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stacklok/toolhive-core/audit/audittest"
	"github.com/stacklok/toolhive-core/logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	auditmw "github.com/stacklok/toolhive-registry-server/internal/audit"
	"github.com/stacklok/toolhive-registry-server/internal/config"
)

// auditedApp runs the app over a fresh database with audit enabled and OAuth
// authentication by iss, writing audit lines to a file through a logger
// built as the serve command builds it, over an operator handler that
// carries an added attribute. It returns the running server and a function
// that closes the audit log and returns its lines.
func auditedApp(
	t *testing.T, iss *testIssuer, opts ...func(*config.Config),
) (*httptest.Server, func() []map[string]any) {
	t.Helper()
	cfg := catalogTestConfig(newTestDatabaseConfig(t))
	cfg.Auth = iss.authConfig()
	for _, opt := range opts {
		opt(cfg)
	}
	logFile := filepath.Join(t.TempDir(), "audit.log")
	cfg.Audit = &config.AuditConfig{Enabled: true, LogFile: logFile}

	base := logging.NewHandler(logging.WithOutput(io.Discard)).WithAttrs([]slog.Attr{slog.String("service", "registry")})
	logger, err := auditmw.NewLogger(base, cfg.Audit, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = logger.Close() })

	app := newTestRegistryApp(t, WithConfig(cfg), WithReconcileOptions(fastReconcile), WithAuditLogger(logger))
	srv := httptest.NewServer(app.GetHTTPServer().Handler)
	t.Cleanup(srv.Close)
	return srv, func() []map[string]any {
		srv.Close()
		require.NoError(t, logger.Close())
		return readJSONLines(t, logFile)
	}
}

func get(t *testing.T, srv *httptest.Server, path string, header http.Header) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+path, nil)
	require.NoError(t, err)
	for k, v := range header {
		req.Header[k] = v
	}
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return resp
}

func TestAudit_LineEnvelope(t *testing.T) {
	t.Parallel()
	iss := newTestIssuer(t)
	srv, auditLines := auditedApp(t, iss)
	token := iss.token(t, jwt.MapClaims{"sub": "alice"})

	for _, path := range []string{
		"/registry/main/v0.1/servers",
		"/registry/main/v0.1/servers/io.example%2Fweather/versions",
		"/registry/main/v0.1/x/dev.toolhive/skills",
	} {
		get(t, srv, path, bearer(token))
	}

	lines := auditLines()
	require.Len(t, lines, 3, "each consumer read is audited")
	for _, line := range lines {
		assert.Equal(t, "audit_event", line["msg"])
		assert.Equal(t, "AUDIT", line["level"])
		assert.Equal(t, "audit", line["logger"])
		assert.NotContains(t, line, "service", "operator logger attributes stay off audit lines")
	}
}

func TestAudit_RequestIDIsServerGenerated(t *testing.T) {
	t.Parallel()
	iss := newTestIssuer(t)
	srv, auditLines := auditedApp(t, iss)

	header := bearer(iss.token(t, jwt.MapClaims{"sub": "alice"}))
	header.Set("X-Request-Id", "client-chosen")
	resp := get(t, srv, "/registry/main/v0.1/servers", header)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	id := resp.Header.Get("X-Request-ID")
	require.NotEmpty(t, id)
	assert.NotEqual(t, "client-chosen", id, "a client's request id is never used as the id")

	lines := auditLines()
	require.Len(t, lines, 1)
	metadata, _ := lines[0]["metadata"].(map[string]any)
	metadataExtra, _ := metadata["extra"].(map[string]any)
	assert.Equal(t, id, metadataExtra["request_id"])
	source, _ := lines[0]["source"].(map[string]any)
	sourceExtra, _ := source["extra"].(map[string]any)
	assert.Equal(t, "client-chosen", sourceExtra["request_id"], "the client's id is kept as its claim")
}

func TestServer_RefusalLimiterClosedOnShutdown(t *testing.T) {
	t.Parallel()
	iss := newTestIssuer(t)
	cfg := catalogTestConfig(newTestDatabaseConfig(t))
	cfg.Auth = iss.authConfig()
	cfg.Auth.Authz = &config.AuthzConfig{Roles: config.RolesConfig{ManageSources: []map[string]any{{"groups": "admins"}}}}
	logFile := filepath.Join(t.TempDir(), "audit.log")
	cfg.Audit = &config.AuditConfig{Enabled: true, LogFile: logFile}
	logger, err := auditmw.NewLogger(slog.DiscardHandler, cfg.Audit, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = logger.Close() })
	app := newTestRegistryApp(t, WithConfig(cfg), WithReconcileOptions(fastReconcile), WithAuditLogger(logger))
	srv := httptest.NewServer(app.GetHTTPServer().Handler)
	t.Cleanup(srv.Close)

	token := iss.token(t, jwt.MapClaims{"sub": "alice"})
	for range 3 {
		resp := get(t, srv, "/v1/sources", bearer(token))
		require.Equal(t, http.StatusForbidden, resp.StatusCode)
	}
	srv.Close()
	require.NoError(t, app.Stop(5*time.Second))
	require.NoError(t, logger.Close())

	lines := readJSONLines(t, logFile)
	require.Len(t, lines, 2, "the first refusal, then its summary")
	for _, line := range lines {
		assert.Equal(t, auditmw.EventRequestAuthorize, line["type"])
	}
	extra := lines[1]["metadata"].(map[string]any)["extra"].(map[string]any)
	assert.EqualValues(t, 2, extra["suppressed"], "Stop writes the pending summary")
}

// put sends a PUT with a JSON body and returns the response status.
func put(t *testing.T, srv *httptest.Server, path, body string, header http.Header) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, srv.URL+path, strings.NewReader(body))
	require.NoError(t, err)
	for k, v := range header {
		req.Header[k] = v
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return resp.StatusCode
}

func TestAudit_ActorFromSubjectClaim(t *testing.T) {
	t.Parallel()
	iss := newTestIssuer(t)
	srv, auditLines := auditedApp(t, iss, func(cfg *config.Config) {
		cfg.Auth.OAuth.Providers[0].SubjectClaim = new("uid")
	})

	token := iss.token(t, jwt.MapClaims{
		"sub": "alice@example.com", "uid": "00u1abcd", "azp": "registry-cli", "name": "Alice",
	})
	require.Equal(t, http.StatusCreated, put(t, srv, "/v1/registries/team-a", `{"sources":["inline"]}`, bearer(token)))
	// The config already has the one managed source allowed, so this create
	// fails with a conflict.
	require.Equal(t, http.StatusConflict, put(t, srv, "/v1/sources/team-a", `{"managed":{}}`, bearer(token)))

	lines := auditLines()
	require.Len(t, lines, 2)
	for _, line := range lines {
		assert.Equal(t, map[string]any{
			"user_id": "00u1abcd", "principal_kind": "user", "issuer": iss.URL, "client_id": "registry-cli", "user": "Alice",
		}, line["subjects"], "user_id is the provider's subject claim, not sub")
	}
	assert.Equal(t, auditmw.EventRegistryCreate, lines[0]["type"])
	assert.Equal(t, "success", lines[0]["outcome"])
	assert.Equal(t, auditmw.EventSourceCreate, lines[1]["type"], "a failed create stays a create")
	assert.Equal(t, "failure", lines[1]["outcome"])
	assert.Equal(t, "conflict", lines[1]["metadata"].(map[string]any)["extra"].(map[string]any)["reason"])

	var output []byte
	for _, line := range lines {
		raw, err := json.Marshal(line)
		require.NoError(t, err)
		output = append(append(output, raw...), '\n')
	}
	audittest.NewChecker(audittest.WithLegacyTypes(auditmw.LegacyEventTypes()...), audittest.WithSecrets(token)).
		AssertConforms(t, output)
}
