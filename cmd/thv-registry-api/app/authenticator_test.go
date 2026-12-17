package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	coreaudit "github.com/stacklok/toolhive-core/audit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	auditmw "github.com/stacklok/toolhive-registry-server/internal/audit"
	"github.com/stacklok/toolhive-registry-server/internal/auth"
	"github.com/stacklok/toolhive-registry-server/internal/config"
)

func TestContextWithVerifiedClaims(t *testing.T) {
	t.Parallel()

	t.Run("attaches claims, default subject actor, and outer identity holder", func(t *testing.T) {
		t.Parallel()

		outerCtx := auth.WithIdentityHolder(context.Background())
		claims := map[string]any{
			"iss":   "https://idp.example.com",
			"sub":   "user-123",
			"name":  "Alice Example",
			"azp":   "cli-client",
			"roles": []any{"admin"},
		}

		ctx := ContextWithVerifiedClaims(outerCtx, claims, "")

		// Claims stored in derived context.
		gotClaims := auth.ClaimsFromContext(ctx)
		require.NotNil(t, gotClaims)
		assert.Equal(t, "user-123", gotClaims["sub"])
		assert.Equal(t, "https://idp.example.com", gotClaims["iss"])

		// Audit actor built from verified claims.
		actor, ok := coreaudit.ActorFromContext(ctx)
		require.True(t, ok)
		wantActor := coreaudit.NewUserActor(
			"user-123",
			"https://idp.example.com",
			coreaudit.WithActorDisplayName("Alice Example"),
			coreaudit.WithActorClientID("cli-client"),
		)
		assert.Equal(t, wantActor, actor)

		// Outer identity holder populated via SetIdentity so outer access logger sees it.
		sub, user := auth.IdentityFromContext(outerCtx)
		assert.Equal(t, "user-123", sub)
		assert.Equal(t, "Alice Example", user)
	})

	t.Run("respects custom subjectClaim", func(t *testing.T) {
		t.Parallel()

		outerCtx := auth.WithIdentityHolder(context.Background())
		claims := map[string]any{
			"iss":   "https://idp.example.com",
			"sub":   "opaque-sub",
			"oid":   "stable-oid-42",
			"email": "bob@example.com",
		}

		ctx := ContextWithVerifiedClaims(outerCtx, claims, "oid")

		actor, ok := coreaudit.ActorFromContext(ctx)
		require.True(t, ok)
		wantActor := coreaudit.NewUserActor(
			"stable-oid-42",
			"https://idp.example.com",
			coreaudit.WithActorDisplayName("bob@example.com"),
		)
		assert.Equal(t, wantActor, actor)

		// Access-log identity still extracts canonical sub and email display name.
		sub, user := auth.IdentityFromContext(outerCtx)
		assert.Equal(t, "opaque-sub", sub)
		assert.Equal(t, "bob@example.com", user)
	})

	t.Run("falls back to service account actor when subjectClaim missing", func(t *testing.T) {
		t.Parallel()

		claims := map[string]any{
			"iss":       "https://idp.example.com",
			"client_id": "workload-svc",
		}

		ctx := ContextWithVerifiedClaims(context.Background(), claims, "oid")

		actor, ok := coreaudit.ActorFromContext(ctx)
		require.True(t, ok)
		wantActor := coreaudit.NewServiceAccountActor(
			"workload-svc",
			coreaudit.WithActorIssuer("https://idp.example.com"),
			coreaudit.WithActorClientID("workload-svc"),
		)
		assert.Equal(t, wantActor, actor)
	})

	t.Run("normalizes nil claims to non-nil empty map to fail closed", func(t *testing.T) {
		t.Parallel()

		outerCtx := auth.WithIdentityHolder(context.Background())
		ctx := ContextWithVerifiedClaims(outerCtx, nil, "")

		gotClaims := auth.ClaimsFromContext(ctx)
		require.NotNil(t, gotClaims, "nil claims must be normalized to non-nil empty map so claims mode fails closed")
		assert.Empty(t, gotClaims)
		_, ok := coreaudit.ActorFromContext(ctx)
		assert.False(t, ok)

		sub, user := auth.IdentityFromContext(outerCtx)
		assert.Empty(t, sub)
		assert.Empty(t, user)
	})

	t.Run("shallow-copies caller map to prevent post-call mutation races", func(t *testing.T) {
		t.Parallel()

		callerClaims := map[string]any{"sub": "alice", "role": "reader"}
		ctx := ContextWithVerifiedClaims(context.Background(), callerClaims, "")
		callerClaims["role"] = "superadmin"

		gotClaims := auth.ClaimsFromContext(ctx)
		require.NotNil(t, gotClaims)
		assert.Equal(t, "reader", gotClaims["role"])
	})
}

func TestMarkAuthenticationRefusal(t *testing.T) {
	t.Parallel()

	assert.Equal(t, auditmw.ReasonMissingToken, AuthRefusalReasonMissingToken)
	assert.Equal(t, auditmw.ReasonInvalidToken, AuthRefusalReasonInvalidToken)

	// No-op when audit is off.
	assert.NotPanics(t, func() {
		MarkAuthenticationRefusal(context.Background(), AuthRefusalReasonMissingToken)
	})

	tests := []struct {
		name   string
		reason string
	}{
		{name: "missing token", reason: AuthRefusalReasonMissingToken},
		{name: "invalid token", reason: AuthRefusalReasonInvalidToken},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			logFile := filepath.Join(t.TempDir(), "audit.log")
			auditCfg := &config.AuditConfig{Enabled: true, LogFile: logFile}
			logger, err := auditmw.NewLogger(slog.DiscardHandler, auditCfg, nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = logger.Close() })
			rec := auditmw.NewRecorder(logger, nil)

			handler := auditmw.RequestIDMiddleware(auditmw.RefusalMiddleware(auditCfg, rec)(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					MarkAuthenticationRefusal(r.Context(), tt.reason)
					w.WriteHeader(http.StatusUnauthorized)
				}),
			))

			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/v1/sources", nil))
			assert.Equal(t, http.StatusUnauthorized, rr.Code)

			require.NoError(t, rec.Close())
			require.NoError(t, logger.Close())

			data, err := os.ReadFile(logFile)
			require.NoError(t, err)
			scanner := bufio.NewScanner(bytes.NewReader(data))
			require.True(t, scanner.Scan(), "expected an audit refusal event line")
			var line map[string]any
			require.NoError(t, json.Unmarshal(scanner.Bytes(), &line))

			assert.Equal(t, auditmw.EventRequestAuthenticate, line["type"])
			meta, _ := line["metadata"].(map[string]any)
			extra, _ := meta["extra"].(map[string]any)
			assert.Equal(t, tt.reason, extra["reason"])
		})
	}
}

func TestAuthenticatorConfigFromInternal(t *testing.T) {
	t.Parallel()

	t.Run("nil auth config defaults realm", func(t *testing.T) {
		t.Parallel()
		got := authenticatorConfigFromInternal(nil)
		assert.Equal(t, auth.DefaultRealm, got.Realm)
		assert.Empty(t, got.Providers)
		assert.False(t, got.InsecureAllowHTTP)
	})

	t.Run("nil oauth preserves insecure flag and defaults realm", func(t *testing.T) {
		t.Parallel()
		got := authenticatorConfigFromInternal(&config.AuthConfig{InsecureAllowHTTP: true})
		assert.Equal(t, auth.DefaultRealm, got.Realm)
		assert.True(t, got.InsecureAllowHTTP)
		assert.Empty(t, got.Providers)
	})

	t.Run("maps all oauth and provider fields", func(t *testing.T) {
		t.Parallel()
		customSub := "oid"
		in := &config.AuthConfig{
			Mode:              config.AuthModeOAuth,
			InsecureAllowHTTP: true,
			OAuth: &config.OAuthConfig{
				ResourceURL: "https://registry.example.com",
				Realm:       "corp-realm",
				Providers: []config.OAuthProviderConfig{
					{
						Name:             "primary",
						IssuerURL:        "https://idp.example.com",
						JwksUrl:          "https://idp.example.com/jwks",
						Audience:         "registry-api",
						ClientID:         "client-1",
						ClientSecretFile: "/etc/secrets/client-secret",
						CACertPath:       "/etc/certs/ca.crt",
						AuthTokenFile:    "/var/run/secrets/token",
						IntrospectionURL: "https://idp.example.com/introspect",
						AllowPrivateIP:   true,
						SubjectClaim:     &customSub,
					},
					{
						Name:      "secondary",
						IssuerURL: "https://idp2.example.com",
						Audience:  "registry-api",
					},
				},
			},
		}

		got := authenticatorConfigFromInternal(in)
		assert.Equal(t, "https://registry.example.com", got.ResourceURL)
		assert.Equal(t, "corp-realm", got.Realm)
		assert.True(t, got.InsecureAllowHTTP)
		require.Len(t, got.Providers, 2)

		assert.Equal(t, OAuthProviderConfig{
			Name:             "primary",
			IssuerURL:        "https://idp.example.com",
			JWKSURL:          "https://idp.example.com/jwks",
			Audience:         "registry-api",
			ClientID:         "client-1",
			ClientSecretFile: "/etc/secrets/client-secret",
			CACertPath:       "/etc/certs/ca.crt",
			AuthTokenFile:    "/var/run/secrets/token",
			IntrospectionURL: "https://idp.example.com/introspect",
			AllowPrivateIP:   true,
			SubjectClaim:     "oid",
		}, got.Providers[0])

		assert.Equal(t, config.DefaultSubjectClaim, got.Providers[1].SubjectClaim)
	})
}

func TestAdaptAuthenticatorFactory(t *testing.T) {
	t.Parallel()

	assert.Nil(t, adaptAuthenticatorFactory(nil))

	t.Run("forwards config, middleware, and close hook", func(t *testing.T) {
		t.Parallel()

		var closed atomic.Bool
		var gotCfg AuthenticatorConfig

		adapted := adaptAuthenticatorFactory(func(_ context.Context, cfg AuthenticatorConfig) (*Authenticator, error) {
			gotCfg = cfg
			return &Authenticator{
				Middleware: func(next http.Handler) http.Handler { return next },
				Close: func() error {
					closed.Store(true)
					return nil
				},
			}, nil
		})

		in := &config.AuthConfig{
			Mode: config.AuthModeOAuth,
			OAuth: &config.OAuthConfig{
				ResourceURL: "https://registry.example.com",
				Providers: []config.OAuthProviderConfig{{
					Name:      "idp",
					IssuerURL: "https://idp.example.com",
					Audience:  "registry",
				}},
			},
		}

		res, err := adapted(context.Background(), in)
		require.NoError(t, err)
		require.NotNil(t, res)
		assert.NotNil(t, res.Middleware)
		require.NotNil(t, res.Close)
		assert.Equal(t, "https://registry.example.com", gotCfg.ResourceURL)
		assert.Equal(t, auth.DefaultRealm, gotCfg.Realm)
		require.Len(t, gotCfg.Providers, 1)
		assert.Equal(t, "idp", gotCfg.Providers[0].Name)

		require.NoError(t, res.Close())
		assert.True(t, closed.Load())
	})

	t.Run("forwards decline (nil authenticator)", func(t *testing.T) {
		t.Parallel()
		adapted := adaptAuthenticatorFactory(func(_ context.Context, _ AuthenticatorConfig) (*Authenticator, error) {
			return nil, nil
		})

		res, err := adapted(context.Background(), &config.AuthConfig{Mode: config.AuthModeOAuth})
		require.NoError(t, err)
		assert.Nil(t, res)
	})

	t.Run("forwards error", func(t *testing.T) {
		t.Parallel()
		wantErr := errors.New("bad jwks")
		adapted := adaptAuthenticatorFactory(func(_ context.Context, _ AuthenticatorConfig) (*Authenticator, error) {
			return nil, wantErr
		})

		res, err := adapted(context.Background(), &config.AuthConfig{Mode: config.AuthModeOAuth})
		assert.ErrorIs(t, err, wantErr)
		assert.Nil(t, res)
	})
}

func TestOAuthProviderConfig_GetClientSecret(t *testing.T) {
	t.Parallel()

	t.Run("empty file path returns empty string without error", func(t *testing.T) {
		t.Parallel()
		p := OAuthProviderConfig{Name: "idp"}
		secret, err := p.GetClientSecret()
		require.NoError(t, err)
		assert.Empty(t, secret)
	})

	t.Run("reads and trims secret from absolute path", func(t *testing.T) {
		t.Parallel()
		secretPath := filepath.Join(t.TempDir(), "client-secret")
		require.NoError(t, os.WriteFile(secretPath, []byte("  super-secret-value \n"), 0o600))

		p := OAuthProviderConfig{Name: "idp", ClientSecretFile: secretPath}
		secret, err := p.GetClientSecret()
		require.NoError(t, err)
		assert.Equal(t, "super-secret-value", secret)
	})

	t.Run("rejects relative path", func(t *testing.T) {
		t.Parallel()
		p := OAuthProviderConfig{Name: "idp", ClientSecretFile: "relative/secret"}
		_, err := p.GetClientSecret()
		require.Error(t, err)
	})
}

func TestWriteAuthenticationError(t *testing.T) {
	t.Parallel()

	assert.Equal(t, auth.ErrorCodeInvalidRequest, AuthErrorInvalidRequest)
	assert.Equal(t, auth.ErrorCodeInvalidToken, AuthErrorInvalidToken)

	t.Run("writes RFC 6750 challenge with resource metadata and JSON body", func(t *testing.T) {
		t.Parallel()

		rr := httptest.NewRecorder()
		cfg := AuthenticatorConfig{
			Realm:       "corp",
			ResourceURL: "https://registry.example.com",
		}
		WriteAuthenticationError(rr, cfg, http.StatusUnauthorized, AuthErrorInvalidToken, "token expired")

		assert.Equal(t, http.StatusUnauthorized, rr.Code)
		assert.Equal(t, "application/json", rr.Header().Get("Content-Type"))
		assert.Equal(
			t,
			`Bearer realm="corp", error="invalid_token", error_description="token expired", `+
				`resource_metadata="https://registry.example.com/.well-known/oauth-protected-resource"`,
			rr.Header().Get("WWW-Authenticate"),
		)

		var body map[string]string
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
		assert.Equal(t, "token expired", body["error"])
	})

	t.Run("defaults empty realm and sanitizes header injection characters", func(t *testing.T) {
		t.Parallel()

		rr := httptest.NewRecorder()
		cfg := AuthenticatorConfig{}
		WriteAuthenticationError(rr, cfg, http.StatusUnauthorized, AuthErrorInvalidRequest, "bad \"header\"\r\nInjected: yes")

		wwwAuth := rr.Header().Get("WWW-Authenticate")
		assert.Contains(t, wwwAuth, `Bearer realm="`+auth.DefaultRealm+`"`)
		assert.NotContains(t, wwwAuth, "\r")
		assert.NotContains(t, wwwAuth, "\n")
		assert.Contains(t, wwwAuth, `error_description="bad \"header\"Injected: yes"`)
	})
}
