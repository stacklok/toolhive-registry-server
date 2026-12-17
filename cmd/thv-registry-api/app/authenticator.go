package app

import (
	"context"
	"maps"
	"net/http"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stacklok/toolhive-core/audit"

	registryapp "github.com/stacklok/toolhive-registry-server/internal/app"
	auditmw "github.com/stacklok/toolhive-registry-server/internal/audit"
	"github.com/stacklok/toolhive-registry-server/internal/auth"
	"github.com/stacklok/toolhive-registry-server/internal/config"
)

// Authentication refusal reasons recorded in audit events when an authenticator
// rejects a request.
const (
	// AuthRefusalReasonMissingToken indicates the request carried no bearer token.
	AuthRefusalReasonMissingToken = auditmw.ReasonMissingToken
	// AuthRefusalReasonInvalidToken indicates the bearer token was malformed or
	// failed validation.
	AuthRefusalReasonInvalidToken = auditmw.ReasonInvalidToken
)

// RFC 6750 Section 3 error codes for WWW-Authenticate Bearer challenges.
const (
	// AuthErrorInvalidRequest indicates a missing or malformed Authorization header.
	AuthErrorInvalidRequest = auth.ErrorCodeInvalidRequest
	// AuthErrorInvalidToken indicates a token that is expired, revoked, malformed,
	// or otherwise failed validation.
	AuthErrorInvalidToken = auth.ErrorCodeInvalidToken
)

// Option configures the Registry API CLI and server assembly.
type Option func(*options)

// Authenticator holds an inner HTTP authentication middleware and an optional
// Close hook invoked during graceful shutdown.
type Authenticator struct {
	// Middleware authenticates incoming HTTP requests before authorization,
	// audit, and API handlers run. Public paths, Cedar anonymous admission,
	// /.well-known/oauth-protected-resource, and audit middlewares remain
	// managed upstream.
	Middleware func(http.Handler) http.Handler

	// Close is an optional cleanup function invoked once after HTTP servers
	// drain during shutdown (or if startup fails after construction), allowing
	// background goroutines such as JWKS refreshers to stop cleanly.
	Close func() error
}

// AuthenticatorConfig carries the OAuth/OIDC settings needed to construct a
// custom authenticator.
type AuthenticatorConfig struct {
	// ResourceURL is the URL identifying this protected resource (RFC 9728),
	// used in WWW-Authenticate resource_metadata parameters.
	ResourceURL string
	// Realm is the protection space identifier for WWW-Authenticate headers
	// (RFC 7235). Defaults to "mcp-registry" when unset in configuration.
	Realm string
	// InsecureAllowHTTP reports whether HTTP (non-HTTPS) issuer/JWKS URLs are
	// allowed (controlled by THV_REGISTRY_INSECURE_URL).
	InsecureAllowHTTP bool
	// Providers lists the configured OAuth/OIDC providers.
	Providers []OAuthProviderConfig
}

// OAuthProviderConfig describes a single OAuth/OIDC provider configured in the
// server's auth.oauth.providers block.
type OAuthProviderConfig struct {
	Name             string
	IssuerURL        string
	JWKSURL          string
	Audience         string
	ClientID         string
	ClientSecretFile string
	CACertPath       string
	AuthTokenFile    string
	IntrospectionURL string
	AllowPrivateIP   bool
	// SubjectClaim names the token claim holding the caller's stable identifier
	// (defaults to "sub" when unset in configuration).
	SubjectClaim string
}

// GetClientSecret reads the provider's client secret from ClientSecretFile
// using the server's canonical secure file reader (enforcing absolute paths
// and symlink resolution). Returns ("", nil) when ClientSecretFile is empty.
func (p OAuthProviderConfig) GetClientSecret() (string, error) {
	return (&config.OAuthProviderConfig{ClientSecretFile: p.ClientSecretFile}).GetClientSecret()
}

// AuthenticatorFactory constructs a custom inner authenticator from the
// server's OAuth configuration.
//
// The factory is called only when auth.mode is oauth (it is skipped in
// anonymous mode). The supplied ctx is canceled during graceful shutdown after
// HTTP servers drain, or if startup fails after the factory returns.
//
// Returning (nil, nil) or an Authenticator with a nil Middleware declines the
// configuration and falls back to the built-in upstream authenticator (for
// example, when a provider uses IntrospectionURL). Returning a non-nil error
// aborts server startup.
type AuthenticatorFactory func(ctx context.Context, cfg AuthenticatorConfig) (*Authenticator, error)

// WithAuthenticatorFactory installs a custom factory for the inner
// authentication middleware.
func WithAuthenticatorFactory(factory AuthenticatorFactory) Option {
	return func(o *options) {
		o.authenticatorFactory = factory
	}
}

// ContextWithVerifiedClaims returns ctx with verified token claims, audit
// actor, and access-log identity attached.
//
// claims is accepted as map[string]any so callers do not need to import a JWT
// library, and is shallow-copied so subsequent caller mutations cannot race
// with downstream readers. A nil claims map is normalized to a non-nil empty
// map so claims-mode authorization still fails closed rather than treating the
// caller as anonymous. subjectClaim names the claim holding the caller's stable
// identifier; an empty string defaults to "sub".
//
// In addition to storing claims and building the audit actor, this helper
// populates the outer access-log identity holder (when present) from the
// canonical sub and display-name claims in claims.
func ContextWithVerifiedClaims(ctx context.Context, claims map[string]any, subjectClaim string) context.Context {
	jwtClaims := jwt.MapClaims{}
	if claims != nil {
		jwtClaims = jwt.MapClaims(maps.Clone(claims))
	}
	if len(jwtClaims) > 0 {
		sub, user := auth.IdentityFromClaims(jwtClaims)
		auth.SetIdentity(ctx, sub, user)
	}
	return auth.ContextWithVerifiedClaims(ctx, jwtClaims, subjectClaim)
}

// MarkAuthenticationRefusal records that the request in ctx was refused by
// authentication for reason (typically AuthRefusalReasonMissingToken or
// AuthRefusalReasonInvalidToken). It is a no-op when audit logging is disabled.
func MarkAuthenticationRefusal(ctx context.Context, reason string) {
	auditmw.MarkAuthenticationRefusal(ctx, reason, audit.Target{})
}

// WriteAuthenticationError writes a JSON error response with an RFC 6750
// compliant WWW-Authenticate Bearer challenge (including realm, error,
// error_description, and resource_metadata when cfg.ResourceURL is set),
// sanitizing header values against header injection.
func WriteAuthenticationError(
	w http.ResponseWriter,
	cfg AuthenticatorConfig,
	status int,
	errCode string,
	description string,
) {
	auth.WriteError(w, cfg.Realm, cfg.ResourceURL, status, errCode, description)
}

type options struct {
	authenticatorFactory AuthenticatorFactory
}

func applyOptions(opts []Option) *options {
	cfg := &options{}
	for _, opt := range opts {
		if opt != nil {
			opt(cfg)
		}
	}
	return cfg
}

func adaptAuthenticatorFactory(factory AuthenticatorFactory) registryapp.AuthenticatorFactory {
	if factory == nil {
		return nil
	}
	return func(ctx context.Context, cfg *config.AuthConfig) (*registryapp.Authenticator, error) {
		custom, err := factory(ctx, authenticatorConfigFromInternal(cfg))
		if err != nil || custom == nil {
			return nil, err
		}
		return &registryapp.Authenticator{
			Middleware: custom.Middleware,
			Close:      custom.Close,
		}, nil
	}
}

func authenticatorConfigFromInternal(cfg *config.AuthConfig) AuthenticatorConfig {
	out := AuthenticatorConfig{
		Realm: auth.DefaultRealm,
	}
	if cfg == nil {
		return out
	}
	out.InsecureAllowHTTP = cfg.InsecureAllowHTTP
	if cfg.OAuth == nil {
		return out
	}
	out.ResourceURL = cfg.OAuth.ResourceURL
	if cfg.OAuth.Realm != "" {
		out.Realm = cfg.OAuth.Realm
	}
	if len(cfg.OAuth.Providers) > 0 {
		out.Providers = make([]OAuthProviderConfig, len(cfg.OAuth.Providers))
		for i := range cfg.OAuth.Providers {
			p := &cfg.OAuth.Providers[i]
			out.Providers[i] = OAuthProviderConfig{
				Name:             p.Name,
				IssuerURL:        p.IssuerURL,
				JWKSURL:          p.JwksUrl,
				Audience:         p.Audience,
				ClientID:         p.ClientID,
				ClientSecretFile: p.ClientSecretFile,
				CACertPath:       p.CACertPath,
				AuthTokenFile:    p.AuthTokenFile,
				IntrospectionURL: p.IntrospectionURL,
				AllowPrivateIP:   p.AllowPrivateIP,
				SubjectClaim:     p.GetSubjectClaim(),
			}
		}
	}
	return out
}
