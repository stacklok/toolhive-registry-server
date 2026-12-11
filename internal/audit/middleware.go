package audit

import (
	"bytes"
	"io"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/stacklok/toolhive-core/audit"

	"github.com/stacklok/toolhive-registry-server/internal/config"
)

// Middleware returns HTTP middleware that records an audit event for each
// request to an audited route. It must be installed after authentication, so
// the request context carries the caller's audit.Actor. A request with no
// actor is served and not recorded.
//
// When cfg is nil or disabled, or rec is nil, the middleware is a no-op
// pass-through.
func Middleware(cfg *config.AuditConfig, rec *Recorder) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if cfg == nil || !cfg.Enabled || rec == nil {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()

			// Inject a mutable carrier so Audited* wrappers can record RouteInfo.
			ctx := newRouteInfoCarrier(r.Context())
			r = r.WithContext(ctx)

			var reqBody []byte
			if cfg.IncludeRequestData && isMutating(r.Method) {
				reqBody = captureRequestBody(r, cfg.GetMaxDataSize())
			}

			ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
			next.ServeHTTP(ww, r)

			// Routes without an Audited* wrapper are not audited.
			info := RouteInfoFromContext(r.Context())
			if info == nil {
				return
			}
			eventType := info.eventType(ww.Status())
			if eventType == "" || !isEventAllowed(eventType, cfg.EventTypes, cfg.ExcludeEventTypes) {
				return
			}

			extra := map[string]any{
				"duration_ms":    time.Since(start).Milliseconds(),
				"response_bytes": ww.BytesWritten(),
			}
			if info.MutationCommitted {
				extra["mutation_committed"] = true
			}
			rec.logRequest(r, requestEvent{
				eventType: eventType, status: ww.Status(), target: info.Target, payload: reqBody, extra: extra,
			})
		})
	}
}

// AuthFailureMiddleware returns HTTP middleware that emits audit events for
// authentication failures (HTTP 401). It must be installed BEFORE the auth
// middleware so it can observe auth rejections.
//
// When cfg is nil or disabled, the middleware is a no-op pass-through.
// This middleware should only be applied to routes that require authentication;
// public routes (health, readiness, etc.) should be excluded at the routing level.
func AuthFailureMiddleware(cfg *config.AuditConfig, logger *Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if cfg == nil || !cfg.Enabled || logger == nil {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
			next.ServeHTTP(ww, r)

			if ww.Status() == http.StatusUnauthorized {
				if isEventAllowed(EventAuthUnauthenticated, cfg.EventTypes, cfg.ExcludeEventTypes) {
					emitAuthFailureEvent(r, logger)
				}
			}
		})
	}
}

// isMutating returns true for methods that modify state.
func isMutating(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodDelete:
		return true
	default:
		return false
	}
}

// isEventAllowed checks whether an event type passes the configured
// whitelist/blacklist filters. An empty whitelist allows all events.
// The blacklist takes precedence.
func isEventAllowed(eventType string, whitelist, blacklist []string) bool {
	for _, excluded := range blacklist {
		if excluded == eventType {
			return false
		}
	}
	if len(whitelist) == 0 {
		return true
	}
	for _, allowed := range whitelist {
		if allowed == eventType {
			return true
		}
	}
	return false
}

// captureRequestBody reads and returns up to maxSize bytes of the request
// body, then replaces r.Body so downstream handlers can still read it.
// The remaining body is NOT buffered into memory — it streams lazily from
// the original reader when downstream handlers consume it.
func captureRequestBody(r *http.Request, maxSize int) []byte {
	if r.Body == nil {
		return nil
	}
	buf, err := io.ReadAll(io.LimitReader(r.Body, int64(maxSize)))
	if err != nil || len(buf) == 0 {
		return nil
	}
	// Restore the body: captured prefix + remaining original body (streamed lazily).
	r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(buf), r.Body))
	return buf
}

// emitAuthFailureEvent builds an audit event for a failed authentication attempt.
func emitAuthFailureEvent(r *http.Request, logger *Logger) {
	source := SourceFromRequest(r)

	target := map[string]string{
		targetFieldMethod: r.Method,
		targetFieldPath:   r.URL.Path,
	}

	event := audit.NewAuditEvent(
		EventAuthUnauthenticated,
		source,
		audit.OutcomeDenied,
		map[string]string{"identity": "unknown"},
		ComponentRegistryAPI,
	).WithTarget(target)

	if reqID := RequestID(r.Context()); reqID != "" {
		event.Metadata.Extra = map[string]any{
			"request_id": reqID,
		}
	}

	event.LogTo(r.Context(), logger.Slog(), audit.LevelAudit)
}
