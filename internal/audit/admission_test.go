package audit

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

	"github.com/stacklok/toolhive-core/audit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stacklok/toolhive-registry-server/internal/config"
)

// readAuditLines parses every JSON line written to path.
func readAuditLines(t *testing.T, path string) []map[string]any {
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

func TestRecordPolicyDecision(t *testing.T) {
	t.Parallel()

	const principal = `https://idp.example|alice`
	tests := []struct {
		name          string
		principal     string
		refuse        bool
		wantType      string
		wantPrincipal any
	}{
		{name: "allowed request event carries the decision", principal: principal,
			wantType: EventSourceRead, wantPrincipal: principal},
		{name: "refusal carries the decision", principal: principal, refuse: true,
			wantType: EventRequestAuthorize, wantPrincipal: principal},
		{name: "no principal records only the revision", wantType: EventSourceRead},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			logFile := filepath.Join(t.TempDir(), "audit.log")
			cfg := &config.AuditConfig{Enabled: true, LogFile: logFile}
			logger, err := NewLogger(slog.DiscardHandler, cfg, nil)
			require.NoError(t, err)
			auditRec := NewRecorder(logger, nil)

			info := &RouteInfo{EventType: EventSourceRead, Target: map[string]string{"method": http.MethodGet, "path": "/v1/sources/s"}}
			inner := withRouteInfo(info, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				RecordPolicyDecision(r.Context(), tt.principal, "sha256:abc")
				if tt.refuse {
					MarkAuthorizationRefusal(r.Context(), ReasonPolicyDenied,
						audit.Target{Type: "sources.read", ID: `Registry::Instance::"catalog"`})
					w.WriteHeader(http.StatusForbidden)
				}
			}))
			req := asUser(httptest.NewRequest(http.MethodGet, "/v1/sources/s", nil), "alice")
			req = req.WithContext(audit.ContextWithRequestID(req.Context(), "req-123"))
			RefusalMiddleware(cfg, auditRec)(Middleware(cfg, auditRec)(inner)).ServeHTTP(httptest.NewRecorder(), req)
			require.NoError(t, auditRec.Close())
			require.NoError(t, logger.Close())

			lines := readAuditLines(t, logFile)
			require.Len(t, lines, 1)
			event := lines[0]
			assert.Equal(t, tt.wantType, event["type"])
			subjects := event["subjects"].(map[string]any)
			assert.Equal(t, tt.wantPrincipal, subjects["cedar_principal"])
			extra := event["metadata"].(map[string]any)["extra"].(map[string]any)
			assert.Equal(t, "sha256:abc", extra["policy_revision"])
			assert.Equal(t, "req-123", extra["request_id"])
		})
	}
}

func TestMiddleware_MutationCommittedExtra(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		committed     bool
		wantCommitted bool
	}{
		{name: "committed mutation is marked", committed: true, wantCommitted: true},
		{name: "uncommitted mutation is not marked", committed: false, wantCommitted: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer

			info := &RouteInfo{
				EventType:         EventSourceCreate,
				MutationCommitted: tt.committed,
				Target:            map[string]string{"method": http.MethodPut, "path": "/v1/sources/s"},
			}
			// A committed mutation is recorded even when the response fails.
			inner := withRouteInfo(info, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			Middleware(enabledConfig(), newTestRecorder(&buf))(inner).ServeHTTP(httptest.NewRecorder(),
				asUser(httptest.NewRequest(http.MethodPut, "/v1/sources/s", nil), "user-1"))

			var event map[string]any
			require.NoError(t, json.Unmarshal(buf.Bytes(), &event), buf.String())
			assert.Equal(t, EventSourceCreate, event["type"])
			extra := event["metadata"].(map[string]any)["extra"].(map[string]any)
			if tt.wantCommitted {
				assert.Equal(t, true, extra["mutation_committed"])
			} else {
				assert.NotContains(t, extra, "mutation_committed")
			}
		})
	}
}
