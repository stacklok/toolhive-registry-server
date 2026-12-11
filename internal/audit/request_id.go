package audit

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"github.com/stacklok/toolhive-core/audit"
)

// RequestIDHeader is the response header that returns the request id.
const RequestIDHeader = "X-Request-ID"

// RequestIDMiddleware generates a request id for every request and returns it
// in the X-Request-ID response header. Audit events and the access log read
// it with audit.RequestIDFromContext. It must be the outermost middleware, so
// every request carries the id, including those authentication rejects.
//
// A request id the client sends is never used, because a client can choose
// it. SourceFromRequest records it as the client's claim instead.
func RequestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := uuid.NewString()
		w.Header().Set(RequestIDHeader, id)
		ctx := audit.ContextWithRequestID(r.Context(), id)
		// Operator logs that read middleware.GetReqID log the same id.
		ctx = context.WithValue(ctx, middleware.RequestIDKey, id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// RequestID returns the request id RequestIDMiddleware stored in ctx, or ""
// when there is none.
func RequestID(ctx context.Context) string {
	id, _ := audit.RequestIDFromContext(ctx)
	return id
}
