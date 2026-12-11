package audit_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stacklok/toolhive-core/audit/audittest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	auditmw "github.com/stacklok/toolhive-registry-server/internal/audit"
	"github.com/stacklok/toolhive-registry-server/internal/auth"
	"github.com/stacklok/toolhive-registry-server/internal/config"
)

// conformanceClaims are the claims of a verified token with every claim the
// server reads for the actor.
var conformanceClaims = jwt.MapClaims{
	"iss": "https://idp.example.com", "sub": "alice@example.com", "name": "Alice", "azp": "registry-cli",
}

// auditServer serves handler behind the server's request id, a stand-in for
// authentication that verifies conformanceClaims as a super admin, and the
// audit middleware. It returns the handler and a function that closes the
// audit log and returns its bytes.
func auditServer(t *testing.T, handler http.Handler) (http.Handler, func() []byte) {
	t.Helper()
	logFile := filepath.Join(t.TempDir(), "audit.log")
	cfg := &config.AuditConfig{Enabled: true, LogFile: logFile}
	logger, err := auditmw.NewLogger(slog.DiscardHandler, cfg, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = logger.Close() })
	rec := auditmw.NewRecorder(logger, nil)

	authenticate := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := auth.ContextWithVerifiedClaims(r.Context(), conformanceClaims)
			ctx = auth.ContextWithRoles(ctx, auth.AllRoles())
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
	chain := auditmw.RequestIDMiddleware(authenticate(auditmw.Middleware(cfg, rec)(handler)))
	return chain, func() []byte {
		require.NoError(t, logger.Close())
		data, err := os.ReadFile(logFile) //nolint:gosec // path is test-controlled
		require.NoError(t, err)
		return data
	}
}

func statusHandler(status int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }
}

func TestAuditConformance_EveryEventType(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	for _, eventType := range auditmw.LegacyEventTypes() {
		mux.Handle("/"+eventType, auditmw.Audited(eventType, auditmw.ResourceTypeSource, "", statusHandler(http.StatusOK)))
	}
	handler, output := auditServer(t, mux)
	for _, eventType := range auditmw.LegacyEventTypes() {
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/"+eventType, nil))
	}

	data := output()
	audittest.NewChecker(audittest.WithLegacyTypes(auditmw.LegacyEventTypes()...)).AssertConforms(t, data)
	written := map[string]bool{}
	for _, line := range decodeLines(t, data) {
		written[line["type"].(string)] = true
	}
	for _, eventType := range auditmw.LegacyEventTypes() {
		assert.True(t, written[eventType], "event type %s is written", eventType)
	}
}

func TestAuditConformance_NoLegacySubjectKeys(t *testing.T) {
	t.Parallel()

	handler, output := auditServer(t, auditmw.Audited(auditmw.EventSourceDelete, auditmw.ResourceTypeSource, "",
		statusHandler(http.StatusNoContent)))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodDelete, "/v1/sources/s", nil))

	lines := decodeLines(t, output())
	require.Len(t, lines, 1)
	subjects := lines[0]["subjects"].(map[string]any)
	for _, key := range []string{"sub", "identity", "role"} {
		assert.NotContains(t, subjects, key)
	}
	assert.Equal(t, map[string]any{
		"user_id": "alice@example.com", "principal_kind": "user", "issuer": "https://idp.example.com",
		"user": "Alice", "client_id": "registry-cli",
	}, subjects)
}

func decodeLines(t *testing.T, data []byte) []map[string]any {
	t.Helper()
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
