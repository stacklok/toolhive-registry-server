package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	coreaudit "github.com/stacklok/toolhive-core/audit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/stacklok/toolhive-registry-server/internal/app/storage/mocks"
	auditmw "github.com/stacklok/toolhive-registry-server/internal/audit"
	"github.com/stacklok/toolhive-registry-server/internal/auth"
	"github.com/stacklok/toolhive-registry-server/internal/config"
	mocksvc "github.com/stacklok/toolhive-registry-server/internal/service/mocks"
)

// customTokenMiddleware accepts "Bearer custom-<sub>" and rejects everything
// else while marking authentication refusals for audit logging.
func customTokenMiddleware(calls *atomic.Int32, issuer string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls != nil {
				calls.Add(1)
			}
			authz := r.Header.Get("Authorization")
			if authz == "" {
				auditmw.MarkAuthenticationRefusal(r.Context(), auditmw.ReasonMissingToken, coreaudit.Target{})
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			sub, ok := strings.CutPrefix(authz, "Bearer custom-")
			if !ok || sub == "" {
				auditmw.MarkAuthenticationRefusal(r.Context(), auditmw.ReasonInvalidToken, coreaudit.Target{})
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			claims := jwt.MapClaims{
				"iss":  issuer,
				"sub":  sub,
				"name": "Custom " + sub,
			}
			auth.SetIdentity(r.Context(), sub, "Custom "+sub)
			next.ServeHTTP(w, r.WithContext(auth.ContextWithVerifiedClaims(r.Context(), claims, "sub")))
		})
	}
}

func TestBuildAuth_WellKnownDecoupledFromAuthMiddleware(t *testing.T) {
	t.Parallel()

	cfg := &registryAppConfig{
		config: &config.Config{
			Auth: &config.AuthConfig{
				Mode: config.AuthModeOAuth,
				OAuth: &config.OAuthConfig{
					ResourceURL: "https://registry.example.com",
					Providers: []config.OAuthProviderConfig{{
						Name:      "idp",
						IssuerURL: "https://idp.example.com",
						Audience:  "registry",
					}},
				},
			},
		},
		authMiddleware: func(next http.Handler) http.Handler { return next },
	}

	closeAuth, err := buildAuth(context.Background(), cfg)
	require.NoError(t, err)
	defer closeAuth()

	require.NotNil(t, cfg.authInfoHandler, "well-known handler must be created even when authMiddleware is pre-set")

	rr := httptest.NewRecorder()
	cfg.authInfoHandler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-protected-resource", nil))
	require.Equal(t, http.StatusOK, rr.Code)

	var body struct {
		Resource             string   `json:"resource"`
		AuthorizationServers []string `json:"authorization_servers"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
	assert.Equal(t, "https://registry.example.com", body.Resource)
	assert.Equal(t, []string{"https://idp.example.com"}, body.AuthorizationServers)
}

func TestBuildAuth_AnonymousModeSkipsCustomFactory(t *testing.T) {
	t.Parallel()

	var factoryCalled atomic.Bool
	cfg := &registryAppConfig{
		config: &config.Config{
			Auth: &config.AuthConfig{Mode: config.AuthModeAnonymous},
		},
		authFactory: func(_ context.Context, _ *config.AuthConfig) (*Authenticator, error) {
			factoryCalled.Store(true)
			return nil, errors.New("should not be called in anonymous mode")
		},
	}

	closeAuth, err := buildAuth(context.Background(), cfg)
	require.NoError(t, err)
	defer closeAuth()

	assert.False(t, factoryCalled.Load(), "custom factory must be skipped in anonymous mode")
	assert.NotNil(t, cfg.authMiddleware)
	assert.Nil(t, cfg.authInfoHandler)
}

func TestBuildAuth_CustomFactoryValidationAndErrors(t *testing.T) {
	t.Parallel()

	t.Run("factory error cancels context and fails build", func(t *testing.T) {
		t.Parallel()
		var receivedCtx context.Context
		cfg := &registryAppConfig{
			config: &config.Config{
				Auth: &config.AuthConfig{
					Mode: config.AuthModeOAuth,
					OAuth: &config.OAuthConfig{
						Providers: []config.OAuthProviderConfig{{
							Name:      "idp",
							IssuerURL: "https://idp.example.com",
							Audience:  "registry",
						}},
					},
				},
			},
			authFactory: func(ctx context.Context, _ *config.AuthConfig) (*Authenticator, error) {
				receivedCtx = ctx
				return nil, errors.New("boom")
			},
		}

		closeAuth, err := buildAuth(context.Background(), cfg)
		require.Error(t, err)
		assert.Nil(t, closeAuth)
		assert.Contains(t, err.Error(), "failed to build auth middleware")
		assert.Contains(t, err.Error(), "boom")
		require.NotNil(t, receivedCtx)
		assert.ErrorIs(t, receivedCtx.Err(), context.Canceled, "factory context must be canceled on error")
	})

	t.Run("factory error closes returned authenticator if non-nil", func(t *testing.T) {
		t.Parallel()
		var closed atomic.Int32
		var receivedCtx context.Context
		cfg := &registryAppConfig{
			config: &config.Config{
				Auth: &config.AuthConfig{
					Mode: config.AuthModeOAuth,
					OAuth: &config.OAuthConfig{
						Providers: []config.OAuthProviderConfig{{
							Name:      "idp",
							IssuerURL: "https://idp.example.com",
							Audience:  "registry",
						}},
					},
				},
			},
			authFactory: func(ctx context.Context, _ *config.AuthConfig) (*Authenticator, error) {
				receivedCtx = ctx
				return &Authenticator{
					Close: func() error {
						closed.Add(1)
						return nil
					},
				}, errors.New("partial init failed")
			},
		}

		closeAuth, err := buildAuth(context.Background(), cfg)
		require.Error(t, err)
		assert.Nil(t, closeAuth)
		assert.Contains(t, err.Error(), "partial init failed")
		assert.ErrorIs(t, receivedCtx.Err(), context.Canceled)
		assert.Equal(t, int32(1), closed.Load())
	})

	t.Run("non-nil authenticator with nil middleware fails build and closes hook", func(t *testing.T) {
		t.Parallel()
		var closed atomic.Int32
		var receivedCtx context.Context
		cfg := &registryAppConfig{
			config: &config.Config{
				Auth: &config.AuthConfig{
					Mode: config.AuthModeOAuth,
					OAuth: &config.OAuthConfig{
						Providers: []config.OAuthProviderConfig{{
							Name:      "idp",
							IssuerURL: "https://idp.example.com",
							Audience:  "registry",
						}},
					},
				},
			},
			authFactory: func(ctx context.Context, _ *config.AuthConfig) (*Authenticator, error) {
				receivedCtx = ctx
				return &Authenticator{
					Middleware: nil,
					Close: func() error {
						closed.Add(1)
						return nil
					},
				}, nil
			},
		}

		closeAuth, err := buildAuth(context.Background(), cfg)
		require.Error(t, err)
		assert.Nil(t, closeAuth)
		assert.Contains(t, err.Error(), "returned nil middleware")
		assert.ErrorIs(t, receivedCtx.Err(), context.Canceled)
		assert.Equal(t, int32(1), closed.Load())
	})

	t.Run("oauth mode with nil OAuth fails without calling factory", func(t *testing.T) {
		t.Parallel()
		var called atomic.Bool
		cfg := &registryAppConfig{
			config: &config.Config{
				Auth: &config.AuthConfig{Mode: config.AuthModeOAuth},
			},
			authFactory: func(_ context.Context, _ *config.AuthConfig) (*Authenticator, error) {
				called.Store(true)
				return &Authenticator{Middleware: func(next http.Handler) http.Handler { return next }}, nil
			},
		}

		_, err := buildAuth(context.Background(), cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "oauth configuration is required")
		assert.False(t, called.Load())
	})

	t.Run("oauth mode with empty providers fails without calling factory", func(t *testing.T) {
		t.Parallel()
		var called atomic.Bool
		cfg := &registryAppConfig{
			config: &config.Config{
				Auth: &config.AuthConfig{
					Mode:  config.AuthModeOAuth,
					OAuth: &config.OAuthConfig{},
				},
			},
			authFactory: func(_ context.Context, _ *config.AuthConfig) (*Authenticator, error) {
				called.Store(true)
				return &Authenticator{Middleware: func(next http.Handler) http.Handler { return next }}, nil
			},
		}

		_, err := buildAuth(context.Background(), cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "at least one provider must be configured")
		assert.False(t, called.Load())
	})

	t.Run("nil auth config fails without calling factory", func(t *testing.T) {
		t.Parallel()
		var called atomic.Bool
		cfg := &registryAppConfig{
			config: &config.Config{Auth: nil},
			authFactory: func(_ context.Context, _ *config.AuthConfig) (*Authenticator, error) {
				called.Store(true)
				return nil, nil
			},
		}

		_, err := buildAuth(context.Background(), cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "auth configuration is required")
		assert.False(t, called.Load())
	})
}

func TestBuildAuth_DeclineFallsBackToUpstream(t *testing.T) {
	t.Parallel()

	iss := newTestIssuer(t)
	token := iss.token(t, jwt.MapClaims{"sub": "upstream-user"})

	authCfg := iss.authConfig()
	authCfg.OAuth.ResourceURL = "https://registry.example.com"
	authCfg.OAuth.Providers[0].IntrospectionURL = iss.URL + "/introspect"

	var declinedCtx context.Context
	cfg := &registryAppConfig{
		config: &config.Config{Auth: authCfg},
		authFactory: func(ctx context.Context, authCfg *config.AuthConfig) (*Authenticator, error) {
			declinedCtx = ctx
			// Simulate declining when a provider uses introspectionUrl.
			for _, p := range authCfg.OAuth.Providers {
				if p.IntrospectionURL != "" {
					return nil, nil
				}
			}
			return nil, errors.New("expected introspection provider")
		},
	}

	closeAuth, err := buildAuth(context.Background(), cfg)
	require.NoError(t, err)
	defer closeAuth()

	require.NotNil(t, declinedCtx)
	assert.ErrorIs(t, declinedCtx.Err(), context.Canceled, "declined factory context must be canceled immediately")
	require.NotNil(t, cfg.authMiddleware)
	require.NotNil(t, cfg.authInfoHandler)

	// Verify the fallback upstream middleware validates tokens from testIssuer.
	var gotSub string
	handler := cfg.authMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSub, _ = auth.IdentityFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	}))

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	handler.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, "upstream-user", gotSub)

	// Verify invalid token is rejected by upstream middleware.
	rrBad := httptest.NewRecorder()
	reqBad := httptest.NewRequest(http.MethodGet, "/test", nil)
	reqBad.Header.Set("Authorization", "Bearer not-a-jwt")
	handler.ServeHTTP(rrBad, reqBad)
	assert.Equal(t, http.StatusUnauthorized, rrBad.Code)
}

func TestNewRegistryApp_StartupFailureClosesCustomAuthenticator(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	mockStorage := mocks.NewMockFactory(ctrl)
	mockStorage.EXPECT().CreateCatalog(gomock.Any(), gomock.Any()).Return(nil, errors.New("db unavailable"))
	mockStorage.EXPECT().Cleanup()

	var authCtx context.Context
	var closeCalls atomic.Int32

	cfg := &config.Config{
		Sources: []config.SourceConfig{{
			Name: "inline",
			File: &config.FileConfig{Data: validInlineRegistry},
		}},
		Registries: []config.RegistryConfig{{Name: "main", Sources: []string{"inline"}}},
		Auth: &config.AuthConfig{
			Mode: config.AuthModeOAuth,
			OAuth: &config.OAuthConfig{
				Providers: []config.OAuthProviderConfig{{
					Name:      "idp",
					IssuerURL: "https://idp.example.com",
					Audience:  "registry",
				}},
			},
		},
	}

	app, err := NewRegistryApp(
		context.Background(),
		WithConfig(cfg),
		WithStorageFactory(mockStorage),
		WithAuthenticatorFactory(func(ctx context.Context, _ *config.AuthConfig) (*Authenticator, error) {
			authCtx = ctx
			return &Authenticator{
				Middleware: func(next http.Handler) http.Handler { return next },
				Close: func() error {
					closeCalls.Add(1)
					return nil
				},
			}, nil
		}),
	)

	require.Error(t, err)
	assert.Nil(t, app)
	require.NotNil(t, authCtx)
	assert.ErrorIs(t, authCtx.Err(), context.Canceled, "auth context must be canceled when startup fails")
	assert.Equal(t, int32(1), closeCalls.Load(), "custom Close hook must run once when startup fails")
}

func TestRegistryApp_StopClosesAuthenticatorAfterHTTPDrain(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	mockSvc := mocksvc.NewMockRegistryService(ctrl)
	mockCoord := &mockCoordinator{}

	var authCtx context.Context
	var closeCalls atomic.Int32
	inFlightEntered := make(chan struct{})
	releaseInFlight := make(chan struct{})
	var ctxErrDuringRequest atomic.Bool
	var closedDuringRequest atomic.Bool

	cfg := &config.Config{
		Auth: &config.AuthConfig{
			Mode: config.AuthModeOAuth,
			OAuth: &config.OAuthConfig{
				ResourceURL: "https://registry.example.com",
				Providers: []config.OAuthProviderConfig{{
					Name:      "idp",
					IssuerURL: "https://idp.example.com",
					Audience:  "registry",
				}},
			},
		},
	}
	appCfg := &registryAppConfig{
		config:          cfg,
		address:         "127.0.0.1:0",
		internalAddress: "127.0.0.1:0",
		requestTimeout:  10 * time.Second,
		readTimeout:     10 * time.Second,
		writeTimeout:    15 * time.Second,
		idleTimeout:     60 * time.Second,
		authFactory: func(ctx context.Context, _ *config.AuthConfig) (*Authenticator, error) {
			authCtx = ctx
			return &Authenticator{
				Middleware: func(next http.Handler) http.Handler { return next },
				Close: func() error {
					closeCalls.Add(1)
					return nil
				},
			}, nil
		},
	}

	closeAuth, err := buildAuth(context.Background(), appCfg)
	require.NoError(t, err)

	// Start a real test HTTP server backed by an app using the same shutdown sequence.
	srv := &http.Server{
		Addr: "127.0.0.1:0",
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			close(inFlightEntered)
			<-releaseInFlight
			if authCtx.Err() != nil {
				ctxErrDuringRequest.Store(true)
			}
			if closeCalls.Load() > 0 {
				closedDuringRequest.Store(true)
			}
			w.WriteHeader(http.StatusOK)
		}),
		ReadHeaderTimeout: time.Second,
	}
	ts := httptest.NewUnstartedServer(srv.Handler)
	ts.Start()
	defer ts.Close()

	appCtx, cancel := context.WithCancel(context.Background())
	regApp := &RegistryApp{
		config: cfg,
		components: &AppComponents{
			Sync:            mockCoord,
			RegistryService: mockSvc,
		},
		httpServer:         ts.Config,
		internalHTTPServer: buildInternalHTTPServer(appCfg, mockSvc),
		ctx:                appCtx,
		cancelFunc:         cancel,
		closeAuth:          closeAuth,
	}

	reqDone := make(chan error, 1)
	go func() {
		resp, reqErr := ts.Client().Get(ts.URL + "/in-flight")
		if reqErr == nil {
			_ = resp.Body.Close()
		}
		reqDone <- reqErr
	}()

	<-inFlightEntered

	stopDone := make(chan error, 1)
	go func() {
		stopDone <- regApp.Stop(5 * time.Second)
	}()

	// Give Stop a moment to enter httpServer.Shutdown while request is in flight.
	time.Sleep(50 * time.Millisecond)
	close(releaseInFlight)

	require.NoError(t, <-reqDone)
	require.NoError(t, <-stopDone)

	assert.False(t, ctxErrDuringRequest.Load(), "auth context should stay active while HTTP requests drain")
	assert.False(t, closedDuringRequest.Load(), "auth Close should run only after HTTP requests drain")
	assert.ErrorIs(t, authCtx.Err(), context.Canceled, "auth context must be canceled after Stop")
	assert.Equal(t, int32(1), closeCalls.Load(), "Close must be called once on Stop")

	// Calling Stop a second time must be idempotent for closeAuth.
	_ = regApp.Stop(time.Second)
	assert.Equal(t, int32(1), closeCalls.Load(), "Close must remain idempotent across repeated Stop calls")
}

func TestNewRegistryApp_CustomAuthenticatorClaimsMode(t *testing.T) {
	t.Parallel()

	const (
		resourceURL = "https://registry.example.com"
		issuerURL   = "https://custom-idp.example.com"
	)

	cfg := catalogTestConfig(newTestDatabaseConfig(t))
	cfg.Auth = &config.AuthConfig{
		Mode:        config.AuthModeOAuth,
		PublicPaths: []string{"/registry/main/v0.1/servers"},
		OAuth: &config.OAuthConfig{
			ResourceURL: resourceURL,
			Realm:       "enterprise",
			Providers: []config.OAuthProviderConfig{{
				Name:      "enterprise-idp",
				IssuerURL: issuerURL,
				Audience:  "registry",
			}},
		},
	}
	auditLog := filepath.Join(t.TempDir(), "audit.log")
	cfg.Audit = &config.AuditConfig{Enabled: true, LogFile: auditLog}

	var mwCalls atomic.Int32
	var closeCalls atomic.Int32
	var authCtx context.Context

	app := newTestRegistryApp(
		t,
		WithConfig(cfg),
		WithReconcileOptions(fastReconcile),
		WithAuthenticatorFactory(func(ctx context.Context, authCfg *config.AuthConfig) (*Authenticator, error) {
			authCtx = ctx
			assert.Equal(t, resourceURL, authCfg.OAuth.ResourceURL)
			assert.Equal(t, "enterprise", authCfg.OAuth.Realm)
			return &Authenticator{
				Middleware: customTokenMiddleware(&mwCalls, issuerURL),
				Close: func() error {
					closeCalls.Add(1)
					return nil
				},
			}, nil
		}),
	)

	// 1. /.well-known/oauth-protected-resource is preserved and bypasses custom authenticator.
	rrWellKnown := serveApp(app, http.MethodGet, "/.well-known/oauth-protected-resource", "", "")
	require.Equal(t, http.StatusOK, rrWellKnown.Code)
	var wellKnown struct {
		Resource             string   `json:"resource"`
		AuthorizationServers []string `json:"authorization_servers"`
	}
	require.NoError(t, json.Unmarshal(rrWellKnown.Body.Bytes(), &wellKnown))
	assert.Equal(t, resourceURL, wellKnown.Resource)
	assert.Equal(t, []string{issuerURL}, wellKnown.AuthorizationServers)
	assert.Equal(t, int32(0), mwCalls.Load(), "well-known endpoint must bypass custom authenticator")

	// 2. Built-in public path (/openapi.json) and configured publicPaths bypass custom authenticator.
	rrOpenAPI := serveApp(app, http.MethodGet, "/openapi.json", "", "")
	assert.Equal(t, http.StatusOK, rrOpenAPI.Code)
	rrPublic := serveApp(app, http.MethodGet, "/registry/main/v0.1/servers", "", "")
	assert.Equal(t, http.StatusOK, rrPublic.Code)
	assert.Equal(t, int32(0), mwCalls.Load(), "public paths must bypass custom authenticator")

	// 3. Protected endpoint without token hits custom authenticator -> 401 + audit refusal.
	rrUnauth := serveApp(app, http.MethodGet, "/v1/me", "", "")
	assert.Equal(t, http.StatusUnauthorized, rrUnauth.Code)
	assert.Equal(t, int32(1), mwCalls.Load())

	// 4. Protected endpoint with custom token succeeds and populates verified claims (/v1/me).
	rrAuth := serveApp(app, http.MethodGet, "/v1/me", "custom-alice", "")
	require.Equal(t, http.StatusOK, rrAuth.Code)
	assert.Equal(t, int32(2), mwCalls.Load())
	var me map[string]any
	require.NoError(t, json.Unmarshal(rrAuth.Body.Bytes(), &me))
	assert.Equal(t, "alice", me["subject"])

	// 5. Stop cancels authCtx, closes custom authenticator, and flushes audit log.
	require.NoError(t, app.Stop(5*time.Second))
	assert.ErrorIs(t, authCtx.Err(), context.Canceled)
	assert.Equal(t, int32(1), closeCalls.Load())

	lines := readJSONLines(t, auditLog)
	var sawRefusal bool
	for _, line := range lines {
		if line["type"] == auditmw.EventRequestAuthenticate {
			sawRefusal = true
			meta, _ := line["metadata"].(map[string]any)
			extra, _ := meta["extra"].(map[string]any)
			assert.Equal(t, auditmw.ReasonMissingToken, extra["reason"])
		}
	}
	assert.True(t, sawRefusal, "expected authentication refusal audit event from custom authenticator")
}

func TestNewRegistryApp_CustomAuthenticatorCedarMode(t *testing.T) {
	t.Parallel()

	const (
		resourceURL = "https://cedar-registry.example.com"
		issuerURL   = "https://cedar-idp.example.com"
	)

	_, dbCfg := newCedarTestDB(t)
	cfg := cedarTestConfig(t, dbCfg, adminPolicy)
	cfg.Auth = &config.AuthConfig{
		Mode: config.AuthModeOAuth,
		OAuth: &config.OAuthConfig{
			ResourceURL: resourceURL,
			Realm:       "corp",
			Providers: []config.OAuthProviderConfig{{
				Name:      "corp-idp",
				IssuerURL: issuerURL,
				Audience:  "registry",
			}},
		},
	}
	cfg.Admin = &config.AdminConfig{Enabled: true}
	require.NoError(t, cfg.ValidateAuthorizationMode())

	var mwCalls atomic.Int32
	app := newTestRegistryApp(
		t,
		WithConfig(cfg),
		WithReconcileOptions(fastReconcile),
		WithAuthenticatorFactory(func(_ context.Context, _ *config.AuthConfig) (*Authenticator, error) {
			return &Authenticator{Middleware: customTokenMiddleware(&mwCalls, issuerURL)}, nil
		}),
	)

	// 1. /.well-known/oauth-protected-resource is preserved in Cedar mode without calling custom middleware.
	rrWellKnown := serveApp(app, http.MethodGet, "/.well-known/oauth-protected-resource", "", "")
	require.Equal(t, http.StatusOK, rrWellKnown.Code)
	assert.Contains(t, rrWellKnown.Body.String(), resourceURL)
	assert.Contains(t, rrWellKnown.Body.String(), issuerURL)
	assert.Equal(t, int32(0), mwCalls.Load())

	// 2. Cedar anonymous admission handles requests without Authorization header without invoking custom authenticator.
	rrAnon := serveApp(app, http.MethodGet, "/registry/main/v0.1/servers", "", "")
	assert.Equal(t, http.StatusOK, rrAnon.Code)
	assert.Equal(t, int32(0), mwCalls.Load(), "anonymous Cedar catalog read must bypass custom authenticator")

	// 3. Authenticated request with custom token reaches Cedar policy evaluation for admin API.
	rrAdmin := serveApp(app, http.MethodGet, "/v1/sources", "custom-admin", "")
	assert.Equal(t, http.StatusOK, rrAdmin.Code)
	assert.Equal(t, int32(1), mwCalls.Load())

	// 4. Non-admin custom token is authenticated by custom middleware and denied (403) by Cedar policy.
	rrForbidden := serveApp(app, http.MethodGet, "/v1/sources", "custom-bob", "")
	assert.Equal(t, http.StatusForbidden, rrForbidden.Code)
	assert.Equal(t, int32(2), mwCalls.Load())
}

func TestNewRegistryApp_DefaultBehaviorUnchanged(t *testing.T) {
	t.Parallel()

	iss := newTestIssuer(t)
	cfg := catalogTestConfig(newTestDatabaseConfig(t))
	cfg.Auth = iss.authConfig()
	cfg.Auth.OAuth.ResourceURL = "https://default.example.com"

	app := newTestRegistryApp(t, WithConfig(cfg), WithReconcileOptions(fastReconcile))

	// Well-known endpoint works.
	rrWellKnown := serveApp(app, http.MethodGet, "/.well-known/oauth-protected-resource", "", "")
	require.Equal(t, http.StatusOK, rrWellKnown.Code)
	assert.Contains(t, rrWellKnown.Body.String(), iss.URL)

	// Missing token rejected.
	rrUnauth := serveApp(app, http.MethodGet, "/v1/me", "", "")
	assert.Equal(t, http.StatusUnauthorized, rrUnauth.Code)

	// Valid JWT from testIssuer accepted.
	token := iss.token(t, jwt.MapClaims{"sub": "default-alice"})
	rrAuth := serveApp(app, http.MethodGet, "/v1/me", token, "")
	require.Equal(t, http.StatusOK, rrAuth.Code)
	var me map[string]any
	require.NoError(t, json.Unmarshal(rrAuth.Body.Bytes(), &me))
	assert.Equal(t, "default-alice", me["subject"])
}

func TestNewRegistryApp_CustomAuthenticatorFailsClosedWithoutClaims(t *testing.T) {
	t.Parallel()

	const (
		resourceURL = "https://registry.example.com"
		issuerURL   = "https://idp.example.com"
	)

	t.Run("forwarding without claims returns 401 and records refusal instead of bypassing authz", func(t *testing.T) {
		t.Parallel()

		cfg := catalogTestConfig(newTestDatabaseConfig(t))
		cfg.Auth = &config.AuthConfig{
			Mode: config.AuthModeOAuth,
			OAuth: &config.OAuthConfig{
				ResourceURL: resourceURL,
				Realm:       "enterprise",
				Providers: []config.OAuthProviderConfig{{
					Name:      "idp",
					IssuerURL: issuerURL,
					Audience:  "registry",
				}},
			},
			Authz: &config.AuthzConfig{
				Roles: config.RolesConfig{
					ManageSources: []map[string]any{{"role": "source-admin"}},
				},
			},
		}
		auditLog := filepath.Join(t.TempDir(), "audit.log")
		cfg.Audit = &config.AuditConfig{Enabled: true, LogFile: auditLog}

		app := newTestRegistryApp(
			t,
			WithConfig(cfg),
			WithReconcileOptions(fastReconcile),
			WithAuthenticatorFactory(func(_ context.Context, _ *config.AuthConfig) (*Authenticator, error) {
				// Buggy middleware that forgets to attach verified claims before calling next.
				return &Authenticator{
					Middleware: func(next http.Handler) http.Handler {
						return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							next.ServeHTTP(w, r)
						})
					},
				}, nil
			}),
		)

		rr := serveApp(app, http.MethodGet, "/v1/sources", "some-token", "")
		assert.Equal(t, http.StatusUnauthorized, rr.Code)
		assert.Contains(t, rr.Header().Get("WWW-Authenticate"), `realm="enterprise"`)
		assert.Contains(t, rr.Header().Get("WWW-Authenticate"), `error="invalid_token"`)
		assert.Contains(t, rr.Header().Get("WWW-Authenticate"), resourceURL+"/.well-known/oauth-protected-resource")

		require.NoError(t, app.Stop(5*time.Second))
		lines := readJSONLines(t, auditLog)
		var sawRefusal bool
		for _, line := range lines {
			if line["type"] == auditmw.EventRequestAuthenticate {
				sawRefusal = true
				meta, _ := line["metadata"].(map[string]any)
				extra, _ := meta["extra"].(map[string]any)
				assert.Equal(t, auditmw.ReasonInvalidToken, extra["reason"])
			}
		}
		assert.True(t, sawRefusal, "expected fail-closed guard to record authentication refusal")
	})

	t.Run("empty non-nil claims are denied by role gates rather than treated as anonymous", func(t *testing.T) {
		t.Parallel()

		cfg := catalogTestConfig(newTestDatabaseConfig(t))
		cfg.Auth = &config.AuthConfig{
			Mode: config.AuthModeOAuth,
			OAuth: &config.OAuthConfig{
				ResourceURL: resourceURL,
				Providers: []config.OAuthProviderConfig{{
					Name:      "idp",
					IssuerURL: issuerURL,
					Audience:  "registry",
				}},
			},
			Authz: &config.AuthzConfig{
				Roles: config.RolesConfig{
					ManageSources: []map[string]any{{"role": "source-admin"}},
				},
			},
		}

		app := newTestRegistryApp(
			t,
			WithConfig(cfg),
			WithReconcileOptions(fastReconcile),
			WithAuthenticatorFactory(func(_ context.Context, _ *config.AuthConfig) (*Authenticator, error) {
				return &Authenticator{
					Middleware: func(next http.Handler) http.Handler {
						return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							ctx := auth.ContextWithVerifiedClaims(r.Context(), jwt.MapClaims{}, "sub")
							next.ServeHTTP(w, r.WithContext(ctx))
						})
					},
				}, nil
			}),
		)

		rr := serveApp(app, http.MethodGet, "/v1/sources", "empty-claims-token", "")
		assert.Equal(t, http.StatusForbidden, rr.Code)
	})
}
