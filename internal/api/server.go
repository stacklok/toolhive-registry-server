// Package api provides the REST API server for MCP Registry access.
package api

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/swaggo/swag/v2"

	// Import generated docs package to register OpenAPI spec via init()
	_ "github.com/stacklok/toolhive-registry-server/docs/thv-registry-api"
	apiv1 "github.com/stacklok/toolhive-registry-server/internal/api/v1"
	auditmw "github.com/stacklok/toolhive-registry-server/internal/audit"
	"github.com/stacklok/toolhive-registry-server/internal/auth"
	"github.com/stacklok/toolhive-registry-server/internal/claims"
	"github.com/stacklok/toolhive-registry-server/internal/config"
	"github.com/stacklok/toolhive-registry-server/internal/service"
	"github.com/stacklok/toolhive-registry-server/internal/versions"
	"github.com/stacklok/toolhive-registry-server/pkg/registry/httpapi"
	"github.com/stacklok/toolhive-registry-server/pkg/registry/persistence"
)

// ServerOption configures the registry API server
type ServerOption func(*serverConfig)

// serverConfig holds the server configuration
type serverConfig struct {
	// These first two fields are private because they are not meant to be
	// shared with the other layers of the application.
	middlewares     []func(http.Handler) http.Handler
	authInfoHandler http.Handler
	authConfig      *config.AuthConfig
	managedSources  ManagedSourceIDs
}

// WithMiddlewares adds middleware to the server
func WithMiddlewares(mw ...func(http.Handler) http.Handler) ServerOption {
	return func(cfg *serverConfig) {
		cfg.middlewares = append(cfg.middlewares, mw...)
	}
}

// WithAuthInfoHandler sets the auth info handler to be mounted at /.well-known/oauth-protected-resource
func WithAuthInfoHandler(handler http.Handler) ServerOption {
	return func(cfg *serverConfig) {
		cfg.authInfoHandler = handler
	}
}

// WithAuthConfig sets the authentication configuration used by the v1 router.
// Both role-based access control (Authz) and publish-time claim enforcement
// (Mode) are derived from it.
func WithAuthConfig(authCfg *config.AuthConfig) ServerOption {
	return func(cfg *serverConfig) {
		cfg.authConfig = authCfg
	}
}

// WithManagedSourceIDs supplies the managed source lookup that keeps
// managed skills' and plugins' v1.5.4 response shape.
func WithManagedSourceIDs(f ManagedSourceIDs) ServerOption {
	return func(cfg *serverConfig) {
		cfg.managedSources = f
	}
}

// NewServer creates and configures the HTTP router. Consumer routes under
// /registry are served by the library's consumer router reading pages;
// admin routes under /v1 by svc.
func NewServer(svc service.RegistryService, pages httpapi.ConsumerPages, opts ...ServerOption) (*chi.Mux, error) {
	// Initialize configuration with defaults
	cfg := &serverConfig{
		middlewares: []func(http.Handler) http.Handler{},
	}

	// Apply options
	for _, opt := range opts {
		opt(cfg)
	}

	r := chi.NewRouter()

	// Apply middleware
	for _, mw := range cfg.middlewares {
		r.Use(mw)
	}

	// Mount OpenAPI endpoint
	r.Get("/openapi.json", openAPIHandler)

	// Mount auth info handler at well-known endpoint (if configured)
	if cfg.authInfoHandler != nil {
		r.Handle("/.well-known/oauth-protected-resource", cfg.authInfoHandler)
	}

	consumer, err := httpapi.ConsumerRouter(compatPages{next: pages, managed: cfg.managedSources},
		httpapi.ConsumerOptions{MapError: mapConsumerError, Decorate: auditConsumerRoute})
	if err != nil {
		return nil, err
	}
	r.Mount("/registry", consumer)
	r.Mount("/v1", apiv1.Router(svc, cfg.authConfig))

	return r, nil
}

// auditConsumerRoute records each consumer read with v1.5.4's audit event
// types and targets; the library's route descriptors carry the same names.
func auditConsumerRoute(route httpapi.RouteDescriptor, next http.Handler) http.Handler {
	switch route.Kind {
	case persistence.ServerKind:
		return auditmw.AuditedServer(route.AuditEvent, next.ServeHTTP)
	case persistence.SkillKind:
		return auditmw.AuditedSkill(route.AuditEvent, next.ServeHTTP)
	case persistence.PluginKind:
		return auditmw.AuditedPlugin(route.AuditEvent, next.ServeHTTP)
	default:
		return next
	}
}

// mapConsumerError keeps v1.5.4's 403 for a registry the caller's claims do
// not reach and its "registry not found" for a missing registry; every other
// error uses the library's sanitized defaults. An error the defaults answer
// with 500 is logged with its cause first, as v1.5.4's "unexpected error".
func mapConsumerError(r *http.Request, _ httpapi.RouteDescriptor, err error) httpapi.ErrorMapping {
	switch {
	case errors.Is(err, claims.ErrRegistryForbidden):
		return httpapi.ErrorMapping{
			Status: http.StatusForbidden, Body: httpapi.ErrorResponse{Error: claims.ErrRegistryForbidden.Error()},
		}
	case errors.Is(err, persistence.ErrViewNotFound):
		return httpapi.ErrorMapping{
			Status: http.StatusNotFound, Body: httpapi.ErrorResponse{Error: "registry not found"},
		}
	case errors.Is(err, persistence.ErrInvalid), errors.Is(err, persistence.ErrNotFound):
		// The library's defaults answer these with 400 and 404.
	default:
		slog.ErrorContext(r.Context(), "unexpected error", "error", err)
	}
	return httpapi.ErrorMapping{}
}

// NewInternalServer creates a minimal HTTP router for internal operational
// endpoints (health, readiness, version, metrics). These endpoints are
// intended to run on a separate port so that Kubernetes probes and metrics
// scrapers hit a dedicated server that carries no authentication or
// application middleware. metricsHandler is mounted at /metrics when
// non-nil; a nil handler means metrics are disabled and the route is
// omitted entirely.
func NewInternalServer(svc service.RegistryService, metricsHandler http.Handler) *chi.Mux {
	r := chi.NewRouter()
	r.Get("/health", healthHandler)
	r.Get("/readiness", readinessHandler(svc))
	r.Get("/version", versionHandler)
	if metricsHandler != nil {
		r.Handle("/metrics", metricsHandler)
	}
	return r
}

// LoggingMiddleware logs HTTP requests, including the authenticated subject
// when available. It installs a mutable identity holder before the chain
// runs because Go's context is replaced (not mutated) by inner middleware
// — the auth middleware's r.WithContext(ctx) is invisible here without a
// shared holder. Auth populates the holder via auth.SetIdentity on success.
func LoggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)

		ctx := auth.WithIdentityHolder(r.Context())
		r = r.WithContext(ctx)

		next.ServeHTTP(ww, r)

		// Determine log level based on status code
		status := ww.Status()
		duration := time.Since(start)
		logLevel := slog.LevelInfo
		if status >= 500 {
			logLevel = slog.LevelError
		} else if status >= 400 {
			logLevel = slog.LevelWarn
		}

		sub, user := auth.IdentityFromContext(r.Context())
		if sub == "" {
			sub = auth.AnonymousSubject
		}

		attrs := []any{
			"method", r.Method,
			"path", r.URL.Path,
			"status", status,
			"duration_ms", duration.Milliseconds(),
			"response_bytes", ww.BytesWritten(),
			"request_id", auditmw.RequestID(r.Context()),
			"remote_addr", r.RemoteAddr,
			"sub", sub,
			"user", user,
		}
		// The X-Request-ID a client or ingress sent, so this line can be
		// joined to the ingress's own logs. request_id is the server's.
		if id := r.Header.Get(auditmw.RequestIDHeader); id != "" {
			if len(id) > maxClientRequestIDLen {
				id = id[:maxClientRequestIDLen]
			}
			attrs = append(attrs, "client_request_id", id)
		}
		slog.Log(r.Context(), logLevel, "HTTP request", attrs...)
	})
}

// maxClientRequestIDLen caps the client's X-Request-ID in the access log, so
// a client cannot bloat every log line. The audit claim has its own, smaller
// cap set by the event's source.extra budget.
const maxClientRequestIDLen = 512

// openAPIDocument renders the OpenAPI document once. swag.ReadDoc rewrites
// the shared spec on every call, so concurrent requests must not call it.
var openAPIDocument = sync.OnceValues(func() (string, error) { return swag.ReadDoc("swagger") })

// openAPIHandler handles OpenAPI specification requests
//
// @Summary		OpenAPI specification
// @Description	Get the OpenAPI 3.1.0 specification for this API
// @Tags		system
// @Produce		json
// @Success		200	{object}	object	"OpenAPI 3.1.0 specification"
// @Failure		500	{object}	map[string]string
// @Router		/openapi.json [get]
func openAPIHandler(w http.ResponseWriter, _ *http.Request) {
	doc, err := openAPIDocument()
	if err != nil {
		slog.Error("Failed to read OpenAPI specification", "error", err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		errorResp := map[string]string{
			"error": "failed to read OpenAPI specification",
		}
		if encodeErr := json.NewEncoder(w).Encode(errorResp); encodeErr != nil {
			slog.Error("Failed to encode OpenAPI error response", "error", encodeErr)
		}
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(doc))
}

// healthHandler handles health check requests.
// Served on the internal port only — not part of the public API.
func healthHandler(w http.ResponseWriter, _ *http.Request) {
	response := HealthResponse{Status: "healthy"}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(response); err != nil {
		slog.Error("Failed to encode health response", "error", err)
	}
}

// readinessHandler handles readiness check requests.
// Served on the internal port only — not part of the public API.
func readinessHandler(svc service.RegistryService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := svc.CheckReadiness(r.Context()); err != nil {
			slog.WarnContext(r.Context(), "Readiness check failed",
				"error", err,
				"remote_addr", r.RemoteAddr)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			errorResp := map[string]string{
				"error": "service not ready",
			}
			if encodeErr := json.NewEncoder(w).Encode(errorResp); encodeErr != nil {
				slog.Error("Failed to encode readiness error response", "error", encodeErr)
			}
			return
		}

		response := ReadinessResponse{Status: "ready"}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if err := json.NewEncoder(w).Encode(response); err != nil {
			slog.Error("Failed to encode readiness response", "error", err)
		}
	}
}

// versionHandler handles version information requests.
// Served on the internal port only — not part of the public API.
func versionHandler(w http.ResponseWriter, _ *http.Request) {
	info := versions.GetVersionInfo()

	response := VersionResponse{
		Version:   info.Version,
		Commit:    info.Commit,
		BuildDate: info.BuildDate,
		GoVersion: info.GoVersion,
		Platform:  info.Platform,
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)

	if err := json.NewEncoder(w).Encode(response); err != nil {
		slog.Error("Failed to encode version info", "error", err)
	}
}
