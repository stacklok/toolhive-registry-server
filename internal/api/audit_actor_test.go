package api_test

import (
	"net/http"

	"github.com/stacklok/toolhive-core/audit"
)

// withAuditActor stores a verified user's audit actor in each request's
// context, as authentication does.
func withAuditActor(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		actor := audit.NewUserActor("user-1", "https://idp.example.com")
		next.ServeHTTP(w, r.WithContext(audit.ContextWithActor(r.Context(), actor)))
	})
}
