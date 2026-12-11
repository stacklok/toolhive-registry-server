package audit

import (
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

	"github.com/stacklok/toolhive-core/audit"
	"github.com/stacklok/toolhive-core/logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/trace"

	"github.com/stacklok/toolhive-registry-server/internal/config"
	"github.com/stacklok/toolhive-registry-server/internal/telemetry"
)

// testAuditEvent is a neutral audit event for the logger tests.
func testAuditEvent() *audit.AuditEvent {
	return audit.NewAuditEvent(EventSourceRead,
		audit.EventSource{Type: audit.SourceTypeNetwork, Value: "192.0.2.10:4242"},
		audit.OutcomeSuccess, map[string]string{"sub": "alice"}, ComponentRegistryAPI)
}

// failingWriter fails every write.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestAuditLogger_NoTraceAttributes(t *testing.T) {
	t.Parallel()

	var auditOut, opOut bytes.Buffer
	base := telemetry.NewTraceLogHandler(logging.NewHandler(logging.WithOutput(&opOut)))
	logger := newSlogLogger(base, &auditOut, true, nil)

	ctx := trace.ContextWithSpanContext(t.Context(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{0x01, 0x02, 0x03},
		SpanID:     trace.SpanID{0x04, 0x05},
		TraceFlags: trace.FlagsSampled,
	}))
	testAuditEvent().LogTo(ctx, logger, audit.LevelAudit)
	logger.InfoContext(ctx, "operator record")

	lines := readJSONBuffer(t, &auditOut)
	require.Len(t, lines, 1)
	assert.NotContains(t, lines[0], "trace_id")
	assert.NotContains(t, lines[0], "span_id")

	opLines := readJSONBuffer(t, &opOut)
	require.Len(t, opLines, 1)
	assert.Equal(t, "operator record", opLines[0]["msg"])
	assert.NotEmpty(t, opLines[0]["trace_id"], "operator records keep trace correlation")
}

func TestAuditLogger_DisabledWritesNothing(t *testing.T) {
	t.Parallel()

	for _, level := range []slog.Level{slog.LevelDebug, slog.LevelInfo, slog.LevelWarn, slog.LevelError} {
		t.Run(level.String(), func(t *testing.T) {
			t.Parallel()

			var auditOut, opOut bytes.Buffer
			logger := newSlogLogger(logging.NewHandler(logging.WithOutput(&opOut), logging.WithLevel(level)),
				&auditOut, false, nil)

			assert.False(t, logger.Enabled(t.Context(), audit.LevelAudit))
			testAuditEvent().LogTo(t.Context(), logger, audit.LevelAudit)

			assert.Empty(t, auditOut.String())
			assert.Empty(t, opOut.String())
		})
	}

	t.Run("no log file is opened", func(t *testing.T) {
		t.Parallel()

		logFile := filepath.Join(t.TempDir(), "audit.log")
		l, err := NewLogger(slog.DiscardHandler, &config.AuditConfig{Enabled: false, LogFile: logFile}, nil)
		require.NoError(t, err)
		testAuditEvent().LogTo(t.Context(), l.Slog(), audit.LevelAudit)
		require.NoError(t, l.Close())

		_, err = os.Stat(logFile)
		assert.ErrorIs(t, err, os.ErrNotExist)
	})
}

func TestAuditLogger_AuditRecordsSkipOperatorLog(t *testing.T) {
	t.Parallel()

	var auditOut, opOut bytes.Buffer
	logger := newSlogLogger(logging.NewHandler(logging.WithOutput(&opOut), logging.WithLevel(slog.LevelDebug)),
		&auditOut, true, nil).With("service", "registry")

	testAuditEvent().LogTo(t.Context(), logger, audit.LevelAudit)
	logger.Info("operator record")

	auditLines := readJSONBuffer(t, &auditOut)
	require.Len(t, auditLines, 1)
	assert.Equal(t, "audit_event", auditLines[0]["msg"])
	assert.Equal(t, "AUDIT", auditLines[0]["level"])
	assert.Equal(t, "audit", auditLines[0]["logger"])
	assert.NotContains(t, auditLines[0], "service", "operator logger attributes stay off audit lines")

	opLines := readJSONBuffer(t, &opOut)
	require.Len(t, opLines, 1, "only the operator record reaches the operator log")
	assert.Equal(t, "operator record", opLines[0]["msg"])
	assert.Equal(t, "registry", opLines[0]["service"])
}

func TestAuditLogger_WriteFailureCounted(t *testing.T) {
	t.Parallel()

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	auditRec := NewRecorder(&Logger{logger: newSlogLogger(slog.DiscardHandler, failingWriter{}, true, mp)}, nil)

	info := &RouteInfo{EventType: EventSourceList, Target: map[string]string{"method": http.MethodGet, "path": "/v1/sources"}}
	inner := withRouteInfo(info, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"sources":[]}`))
	}))
	rec := httptest.NewRecorder()
	Middleware(enabledConfig(), auditRec)(inner).ServeHTTP(rec, asUser(httptest.NewRequest(http.MethodGet, "/v1/sources", nil), "user-1"))

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.JSONEq(t, `{"sources":[]}`, rec.Body.String())

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	var failures int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != audit.WriteFailuresMetricName {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			require.True(t, ok)
			for _, dp := range sum.DataPoints {
				failures += dp.Value
			}
		}
	}
	assert.Equal(t, int64(1), failures)
}

// readJSONBuffer parses every JSON line written to buf.
func readJSONBuffer(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var lines []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var m map[string]any
		require.NoError(t, json.Unmarshal(line, &m), string(line))
		lines = append(lines, m)
	}
	return lines
}
