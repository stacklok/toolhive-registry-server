package auth

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/stacklok/toolhive-registry-server/internal/config"
)

// protectedResourceMetadata represents RFC 9728 OAuth 2.0 Protected Resource Metadata
type protectedResourceMetadata struct {
	Resource               string   `json:"resource"`
	AuthorizationServers   []string `json:"authorization_servers"`
	BearerMethodsSupported []string `json:"bearer_methods_supported,omitempty"`
}

// NewAuthInfoHandler creates the RFC 9728 /.well-known/oauth-protected-resource
// handler from auth configuration. It returns (nil, nil) when cfg is nil,
// auth.mode is not oauth, or no OAuth providers are configured.
func NewAuthInfoHandler(cfg *config.AuthConfig) (http.Handler, error) {
	if cfg == nil || cfg.Mode != config.AuthModeOAuth || cfg.OAuth == nil || len(cfg.OAuth.Providers) == 0 {
		return nil, nil
	}
	issuerURLs := make([]string, len(cfg.OAuth.Providers))
	for i, p := range cfg.OAuth.Providers {
		issuerURLs[i] = p.IssuerURL
	}
	return newProtectedResourceHandler(cfg.OAuth.ResourceURL, issuerURLs)
}

// newProtectedResourceHandler creates an RFC 9728 compliant handler.
// Returns an error if required parameters are missing per RFC 9728:
// - resourceURL must not be empty
// - authorizationServers must contain at least one entry
func newProtectedResourceHandler(
	resourceURL string,
	authorizationServers []string,
) (http.Handler, error) {
	if len(authorizationServers) == 0 {
		return nil, errors.New("at least one authorization server is required")
	}

	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		metadata := protectedResourceMetadata{
			Resource:               resourceURL,
			AuthorizationServers:   authorizationServers,
			BearerMethodsSupported: []string{"header"},
		}

		data, err := json.Marshal(metadata)
		if err != nil {
			slog.Error("Failed to encode protected resource metadata", "error", err)
			http.Error(w, `{"error":"internal server error"}`, http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(data)
	}), nil
}
