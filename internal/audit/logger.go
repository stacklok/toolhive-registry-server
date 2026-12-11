package audit

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/stacklok/toolhive-core/audit"
	"go.opentelemetry.io/otel/metric"

	"github.com/stacklok/toolhive-registry-server/internal/config"
)

// Logger is the server's logger, with audit records split from operator
// records, and the audit log file it writes to, if any.
type Logger struct {
	logger *slog.Logger
	closer io.Closer // non-nil only when writing to a file
}

// NewLogger wraps base with the toolhive-core audit handler middleware as the
// outermost handler. Audit records are written as JSON lines with
// logger=audit to cfg.LogFile, or to stdout when it is empty, and never reach
// base. Every other record goes to base unchanged. Failed audit writes are
// counted on mp. When audit is disabled, audit records are dropped and no
// file is opened. The returned Logger must be closed via Close() on shutdown.
func NewLogger(base slog.Handler, cfg *config.AuditConfig, mp metric.MeterProvider) (*Logger, error) {
	enabled := cfg != nil && cfg.Enabled
	var w io.Writer = os.Stdout
	var closer io.Closer

	if enabled && cfg.LogFile != "" {
		cleanPath := filepath.Clean(cfg.LogFile)
		//nolint:gosec // path is cleaned; user-configured audit log destination
		f, err := os.OpenFile(cleanPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			return nil, fmt.Errorf("failed to open audit log file %q: %w", cleanPath, err)
		}
		w = f
		closer = f
	}

	return &Logger{
		logger: newSlogLogger(base, w, enabled, mp),
		closer: closer,
	}, nil
}

func newSlogLogger(base slog.Handler, w io.Writer, enabled bool, mp metric.MeterProvider) *slog.Logger {
	return slog.New(audit.HandlerMiddleware(
		audit.WithEnabled(enabled),
		audit.WithWriter(w),
		audit.WithMeterProvider(mp),
	)(base))
}

// Slog returns the logger, for operator records and AuditEvent.LogTo().
func (l *Logger) Slog() *slog.Logger {
	return l.logger
}

// Admission records a Cedar authorization decision (allow, deny or error) for
// a request, separately from the request's own audit event.
func (l *Logger) Admission(ctx context.Context, request *http.Request, actor, action, resource, revision, decision string) {
	outcome := audit.OutcomeDenied
	switch decision {
	case "allow":
		outcome = audit.OutcomeSuccess
	case "error":
		outcome = audit.OutcomeError
	}
	// Same source as the request's own event, and its request ID, so the two
	// events can be joined.
	event := audit.NewAuditEvent("authorization.admission",
		SourceFromRequest(request), outcome, map[string]string{"actor": actor}, ComponentRegistryAPI,
	).WithTarget(map[string]string{"action": action, "resource": resource})
	extra := map[string]any{"decision": decision, "policy_revision": revision}
	if reqID := middleware.GetReqID(request.Context()); reqID != "" {
		extra["request_id"] = reqID
	}
	event.Metadata.Extra = extra
	event.LogTo(ctx, l.Slog(), audit.LevelAudit)
}

// Close releases any resources held by the logger (e.g., open file handles).
func (l *Logger) Close() error {
	if l.closer != nil {
		return l.closer.Close()
	}
	return nil
}
