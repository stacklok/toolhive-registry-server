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
// actor is served and not recorded. A request a check below it marked as
// refused (see MarkAuthorizationRefusal) is recorded as that refusal instead.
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

			state, r := withRequestState(r)
			// Inject a mutable carrier so Audited* wrappers can record RouteInfo.
			r = r.WithContext(newRouteInfoCarrier(r.Context()))

			var reqBody []byte
			if cfg.IncludeRequestData && isMutating(r.Method) {
				reqBody = captureRequestBody(r, cfg.GetMaxDataSize())
			}

			ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
			next.ServeHTTP(ww, r)

			if ref, ok := state.takeRefusal(); ok {
				if isEventAllowed(ref.eventType, cfg.EventTypes, cfg.ExcludeEventTypes) {
					rec.logRefusal(r, ref)
				}
				return
			}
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
			if _, ok := audit.ActorFromContext(r.Context()); ok {
				state.setRecorded()
			}
			rec.logRequest(r, requestEvent{
				eventType: eventType, status: ww.Status(), target: info.Target, payload: reqBody, extra: extra,
			})
		})
	}
}

// RefusalMiddleware returns HTTP middleware that records the requests
// authentication refused. It must be installed before authentication, which
// marks its refusals with MarkAuthenticationRefusal; a 401 nothing marked is
// recorded with reason unauthenticated. Each is an anonymous refusal of type
// registry.request.authenticate, written through the recorder's refusal
// limiter. Public routes (health, readiness, etc.) should be excluded at the
// routing level.
//
// When cfg is nil or disabled, or rec is nil, the middleware is a no-op
// pass-through.
func RefusalMiddleware(cfg *config.AuditConfig, rec *Recorder) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if cfg == nil || !cfg.Enabled || rec == nil {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			state, r := withRequestState(r)
			ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
			next.ServeHTTP(ww, r)

			ref, ok := state.takeRefusal()
			if !ok {
				if ww.Status() != http.StatusUnauthorized || state.isRecorded() {
					return
				}
				ref = refusal{eventType: EventRequestAuthenticate, reason: reasonUnauthenticated, actor: audit.NewAnonymousActor()}
			}
			if isEventAllowed(ref.eventType, cfg.EventTypes, cfg.ExcludeEventTypes) {
				rec.logRefusal(r, ref)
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
