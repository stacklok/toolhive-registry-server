package audit

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/stacklok/toolhive-core/audit"
	"github.com/stacklok/toolhive-core/audit/audittest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/stacklok/toolhive-registry-server/internal/config"
)

// testIssuer is the token issuer of the test actors.
const testIssuer = "https://idp.example.com"

// newTestLogger creates a Logger that writes audit lines to the provided buffer.
func newTestLogger(buf *bytes.Buffer) *Logger {
	return &Logger{logger: newSlogLogger(slog.DiscardHandler, buf, true, nil)}
}

// newTestRecorder creates a Recorder that writes audit lines to buf.
func newTestRecorder(buf *bytes.Buffer) *Recorder {
	return NewRecorder(newTestLogger(buf), nil)
}

// asUser returns req as sent by a verified user with id userID.
func asUser(req *http.Request, userID string, opts ...audit.ActorOption) *http.Request {
	return req.WithContext(audit.ContextWithActor(req.Context(), audit.NewUserActor(userID, testIssuer, opts...)))
}

// decodeLine decodes the single audit line in buf.
func decodeLine(t *testing.T, buf *bytes.Buffer) map[string]any {
	t.Helper()
	var event map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &event), buf.String())
	return event
}

// enabledConfig returns a minimal enabled AuditConfig for testing.
func enabledConfig() *config.AuditConfig {
	return &config.AuditConfig{Enabled: true}
}

// withRouteInfo is a test helper that simulates an audited* wrapper by writing
// the given RouteInfo into the middleware-injected carrier. It must be used as
// a layer between Middleware and the actual inner handler.
func withRouteInfo(info *RouteInfo, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setRouteInfo(r.Context(), info)
		h.ServeHTTP(w, r)
	})
}

// --- Middleware tests ---

func TestMiddleware_Disabled(t *testing.T) {
	t.Parallel()

	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	tests := []struct {
		name string
		cfg  *config.AuditConfig
		rec  *Recorder
	}{
		{name: "nil config", cfg: nil, rec: newTestRecorder(&bytes.Buffer{})},
		{name: "disabled config", cfg: &config.AuditConfig{Enabled: false}, rec: newTestRecorder(&bytes.Buffer{})},
		{name: "nil recorder", cfg: enabledConfig(), rec: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			handler := Middleware(tt.cfg, tt.rec)(inner)
			req := httptest.NewRequest(http.MethodPut, "/v1/sources/test", nil)
			rec := httptest.NewRecorder()

			handler.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusOK, rec.Code)
		})
	}
}

func TestMiddleware_SkipsUnannotatedPaths(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		path string
	}{
		{name: "health endpoint", path: "/health"},
		{name: "non-v1 registry path", path: "/registry/something"},
		{name: "unknown v1 path", path: "/v1/unknown-endpoint"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var buf bytes.Buffer
			auditRec := newTestRecorder(&buf)

			handler := Middleware(enabledConfig(), auditRec)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))

			req := httptest.NewRequest(http.MethodDelete, tt.path, nil)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusOK, rec.Code)
			assert.Empty(t, buf.String(), "unannotated path should not produce audit events")
		})
	}
}

func TestMiddleware_EmitsAuditEvent(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		method          string
		path            string
		innerStatus     int
		routeInfo       *RouteInfo
		userID          string
		expectEventType string
		expectOutcome   string
		expectReason    string
		expectNoEvent   bool
	}{
		{
			name:        "PUT source with 200 emits source.update",
			method:      http.MethodPut,
			path:        "/v1/sources/my-source",
			innerStatus: http.StatusOK,
			routeInfo: &RouteInfo{
				OnCreate: EventSourceCreate,
				OnUpdate: EventSourceUpdate,
				Target:   map[string]string{"method": http.MethodPut, "path": "/v1/sources/my-source", "resource_type": ResourceTypeSource, "resource_name": "my-source"},
			},
			userID:          "user-123",
			expectEventType: EventSourceUpdate,
			expectOutcome:   "success",
		},
		{
			name:        "PUT source with 201 emits source.create",
			method:      http.MethodPut,
			path:        "/v1/sources/my-source",
			innerStatus: http.StatusCreated,
			routeInfo: &RouteInfo{
				OnCreate: EventSourceCreate,
				OnUpdate: EventSourceUpdate,
				Target:   map[string]string{"method": http.MethodPut, "path": "/v1/sources/my-source", "resource_type": ResourceTypeSource, "resource_name": "my-source"},
			},
			userID:          "user-123",
			expectEventType: EventSourceCreate,
			expectOutcome:   "success",
		},
		{
			name:        "PUT registry with 201 emits registry.create",
			method:      http.MethodPut,
			path:        "/v1/registries/my-reg",
			innerStatus: http.StatusCreated,
			routeInfo: &RouteInfo{
				OnCreate: EventRegistryCreate,
				OnUpdate: EventRegistryUpdate,
				Target:   map[string]string{"method": http.MethodPut, "path": "/v1/registries/my-reg", "resource_type": ResourceTypeRegistry, "resource_name": "my-reg"},
			},
			userID:          "user-456",
			expectEventType: EventRegistryCreate,
			expectOutcome:   "success",
		},
		{
			name:        "DELETE source returns 403",
			method:      http.MethodDelete,
			path:        "/v1/sources/my-source",
			innerStatus: http.StatusForbidden,
			routeInfo: &RouteInfo{
				EventType: EventSourceDelete,
				Target:    map[string]string{"method": http.MethodDelete, "path": "/v1/sources/my-source", "resource_type": ResourceTypeSource, "resource_name": "my-source"},
			},
			userID:          "blocked-user",
			expectEventType: EventSourceDelete,
			expectOutcome:   "denied",
			expectReason:    "forbidden",
		},
		{
			name:        "POST entry with server error",
			method:      http.MethodPost,
			path:        "/v1/entries",
			innerStatus: http.StatusInternalServerError,
			routeInfo: &RouteInfo{
				EventType: EventEntryPublish,
				Target:    map[string]string{"method": http.MethodPost, "path": "/v1/entries", "resource_type": ResourceTypeEntry},
			},
			userID:          "user-456",
			expectEventType: EventEntryPublish,
			expectOutcome:   "error",
		},
		{
			name:        "DELETE registry with 404 failure",
			method:      http.MethodDelete,
			path:        "/v1/registries/my-reg",
			innerStatus: http.StatusNotFound,
			routeInfo: &RouteInfo{
				EventType: EventRegistryDelete,
				Target:    map[string]string{"method": http.MethodDelete, "path": "/v1/registries/my-reg", "resource_type": ResourceTypeRegistry, "resource_name": "my-reg"},
			},
			userID:          "user-789",
			expectEventType: EventRegistryDelete,
			expectOutcome:   "failure",
			expectReason:    "not_found",
		},
		{
			name:        "request with no actor is not recorded",
			method:      http.MethodPut,
			path:        "/v1/sources/anon-source",
			innerStatus: http.StatusOK,
			routeInfo: &RouteInfo{
				OnCreate: EventSourceCreate,
				OnUpdate: EventSourceUpdate,
				Target:   map[string]string{"method": http.MethodPut, "path": "/v1/sources/anon-source", "resource_type": ResourceTypeSource, "resource_name": "anon-source"},
			},
			expectNoEvent: true,
		},
		{
			name:        "DELETE entry version",
			method:      http.MethodDelete,
			path:        "/v1/entries/tool/my-tool/versions/1.0.0",
			innerStatus: http.StatusNoContent,
			routeInfo: &RouteInfo{
				EventType: EventEntryDelete,
				Target:    map[string]string{"method": http.MethodDelete, "path": "/v1/entries/tool/my-tool/versions/1.0.0", "resource_type": ResourceTypeEntry, "entry_type": "tool", "resource_name": "my-tool", "version": "1.0.0"},
			},
			userID:          "user-del",
			expectEventType: EventEntryDelete,
			expectOutcome:   "success",
		},
		{
			name:        "PUT entry claims",
			method:      http.MethodPut,
			path:        "/v1/entries/tool/my-tool/claims",
			innerStatus: http.StatusOK,
			routeInfo: &RouteInfo{
				EventType: EventEntryClaims,
				Target:    map[string]string{"method": http.MethodPut, "path": "/v1/entries/tool/my-tool/claims", "resource_type": ResourceTypeEntry, "entry_type": "tool", "resource_name": "my-tool"},
			},
			userID:          "admin-1",
			expectEventType: EventEntryClaims,
			expectOutcome:   "success",
		},
		{
			name:        "GET source emits source.read",
			method:      http.MethodGet,
			path:        "/v1/sources/my-source",
			innerStatus: http.StatusOK,
			routeInfo: &RouteInfo{
				EventType: EventSourceRead,
				Target:    map[string]string{"method": http.MethodGet, "path": "/v1/sources/my-source", "resource_type": ResourceTypeSource, "resource_name": "my-source"},
			},
			userID:          "reader-1",
			expectEventType: EventSourceRead,
			expectOutcome:   "success",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var buf bytes.Buffer
			auditRec := newTestRecorder(&buf)

			inner := withRouteInfo(tt.routeInfo, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.innerStatus)
			}))
			handler := Middleware(enabledConfig(), auditRec)(inner)

			req := httptest.NewRequest(tt.method, tt.path, nil)
			if tt.userID != "" {
				req = asUser(req, tt.userID)
			}

			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, req)

			assert.Equal(t, tt.innerStatus, recorder.Code)
			if tt.expectNoEvent {
				assert.Empty(t, buf.String())
				return
			}

			event := decodeLine(t, &buf)
			assert.Equal(t, "audit_event", event["msg"])
			assert.Equal(t, tt.expectEventType, event["type"])
			assert.Equal(t, tt.expectOutcome, event["outcome"])
			assert.Equal(t, ComponentRegistryAPI, event["component"])
			assert.Equal(t, map[string]any{"user_id": tt.userID, "principal_kind": "user", "issuer": testIssuer},
				event["subjects"])
			extra := event["metadata"].(map[string]any)["extra"].(map[string]any)
			if tt.expectReason != "" {
				assert.Equal(t, tt.expectReason, extra["reason"])
			} else {
				assert.NotContains(t, extra, "reason")
			}
		})
	}
}

func TestMiddleware_EmitsResourceDetail(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		method       string
		path         string
		innerStatus  int
		routeInfo    *RouteInfo
		expectFields []string
	}{
		{
			name:        "source target includes resource_type and resource_name",
			method:      http.MethodPut,
			path:        "/v1/sources/my-source",
			innerStatus: http.StatusOK,
			routeInfo: &RouteInfo{
				OnCreate: EventSourceCreate,
				OnUpdate: EventSourceUpdate,
				Target:   map[string]string{"method": http.MethodPut, "path": "/v1/sources/my-source", "resource_type": ResourceTypeSource, "resource_name": "my-source"},
			},
			expectFields: []string{
				"resource_type", "source",
				"resource_name", "my-source",
			},
		},
		{
			name:        "registry target includes resource_type and resource_name",
			method:      http.MethodDelete,
			path:        "/v1/registries/my-reg",
			innerStatus: http.StatusNoContent,
			routeInfo: &RouteInfo{
				EventType: EventRegistryDelete,
				Target:    map[string]string{"method": http.MethodDelete, "path": "/v1/registries/my-reg", "resource_type": ResourceTypeRegistry, "resource_name": "my-reg"},
			},
			expectFields: []string{
				"resource_type", "registry",
				"resource_name", "my-reg",
			},
		},
		{
			name:        "entry version target includes entry_type and version",
			method:      http.MethodDelete,
			path:        "/v1/entries/server/my-server/versions/1.2.3",
			innerStatus: http.StatusNoContent,
			routeInfo: &RouteInfo{
				EventType: EventEntryDelete,
				Target: map[string]string{
					"method":        http.MethodDelete,
					"path":          "/v1/entries/server/my-server/versions/1.2.3",
					"resource_type": ResourceTypeEntry,
					"entry_type":    "server",
					"resource_name": "my-server",
					"version":       "1.2.3",
				},
			},
			expectFields: []string{
				"resource_type", "entry",
				"entry_type", "server",
				"resource_name", "my-server",
				"version", "1.2.3",
			},
		},
		{
			name:        "entry publish target includes resource_type",
			method:      http.MethodPost,
			path:        "/v1/entries",
			innerStatus: http.StatusCreated,
			routeInfo: &RouteInfo{
				EventType: EventEntryPublish,
				Target:    map[string]string{"method": http.MethodPost, "path": "/v1/entries", "resource_type": ResourceTypeEntry},
			},
			expectFields: []string{
				"resource_type", "entry",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var buf bytes.Buffer
			auditRec := newTestRecorder(&buf)

			inner := withRouteInfo(tt.routeInfo, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.innerStatus)
			}))
			handler := Middleware(enabledConfig(), auditRec)(inner)

			req := httptest.NewRequest(tt.method, tt.path, nil)
			req = asUser(req, "user")

			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			logOutput := buf.String()
			for _, field := range tt.expectFields {
				assert.Contains(t, logOutput, field, "expected field %q in log output", field)
			}
		})
	}
}

func TestMiddleware_EmitsMetadata(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	auditRec := newTestRecorder(&buf)

	routeInfo := &RouteInfo{
		OnCreate: EventSourceCreate,
		OnUpdate: EventSourceUpdate,
		Target:   map[string]string{"method": http.MethodPut, "path": "/v1/sources/test-src", "resource_type": ResourceTypeSource, "resource_name": "test-src"},
	}
	inner := withRouteInfo(routeInfo, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	handler := Middleware(enabledConfig(), auditRec)(inner)

	req := httptest.NewRequest(http.MethodPut, "/v1/sources/test-src", nil)
	req = asUser(req, "user")

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	logOutput := buf.String()
	assert.Contains(t, logOutput, "duration_ms")
	assert.Contains(t, logOutput, "response_bytes")
}

func TestMiddleware_IncludesRequestID(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	auditRec := newTestRecorder(&buf)

	routeInfo := &RouteInfo{
		OnCreate: EventSourceCreate,
		OnUpdate: EventSourceUpdate,
		Target:   map[string]string{"method": http.MethodPut, "path": "/v1/sources/test-src", "resource_type": ResourceTypeSource, "resource_name": "test-src"},
	}
	inner := withRouteInfo(routeInfo, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	handler := RequestIDMiddleware(Middleware(enabledConfig(), auditRec)(inner))

	req := httptest.NewRequest(http.MethodPut, "/v1/sources/test-src", nil)
	req = asUser(req, "user")
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	var event map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &event), buf.String())
	extra := event["metadata"].(map[string]any)["extra"].(map[string]any)
	require.NotEmpty(t, rec.Header().Get(RequestIDHeader))
	assert.Equal(t, rec.Header().Get(RequestIDHeader), extra["request_id"])
}

func TestMiddleware_RicherSubjects(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		opts           []audit.ActorOption
		expectSubjects map[string]any
	}{
		{
			name: "display name is the user",
			opts: []audit.ActorOption{audit.WithActorDisplayName("Alice Example")},
			expectSubjects: map[string]any{
				"user_id": "user-1", "principal_kind": "user", "issuer": testIssuer, "user": "Alice Example",
			},
		},
		{
			name: "client id is recorded",
			opts: []audit.ActorOption{audit.WithActorClientID("registry-cli")},
			expectSubjects: map[string]any{
				"user_id": "user-1", "principal_kind": "user", "issuer": testIssuer, "client_id": "registry-cli",
			},
		},
		{
			name: "display name and client id together",
			opts: []audit.ActorOption{audit.WithActorDisplayName("Alice"), audit.WithActorClientID("registry-cli")},
			expectSubjects: map[string]any{
				"user_id": "user-1", "principal_kind": "user", "issuer": testIssuer,
				"user": "Alice", "client_id": "registry-cli",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var buf bytes.Buffer
			auditRec := newTestRecorder(&buf)

			routeInfo := &RouteInfo{
				OnCreate: EventSourceCreate,
				OnUpdate: EventSourceUpdate,
				Target:   map[string]string{"method": http.MethodPut, "path": "/v1/sources/my-source", "resource_type": ResourceTypeSource, "resource_name": "my-source"},
			}
			inner := withRouteInfo(routeInfo, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))
			handler := Middleware(enabledConfig(), auditRec)(inner)

			req := asUser(httptest.NewRequest(http.MethodPut, "/v1/sources/my-source", nil), "user-1", tt.opts...)
			handler.ServeHTTP(httptest.NewRecorder(), req)

			assert.Equal(t, tt.expectSubjects, decodeLine(t, &buf)["subjects"])
		})
	}
}

func TestMiddleware_RequestBodyCapture(t *testing.T) {
	t.Parallel()

	t.Run("captures body for mutating request when IncludeRequestData is true", func(t *testing.T) {
		t.Parallel()

		var buf bytes.Buffer
		auditRec := newTestRecorder(&buf)

		cfg := &config.AuditConfig{
			Enabled:            true,
			IncludeRequestData: true,
		}

		routeInfo := &RouteInfo{
			OnCreate: EventSourceCreate,
			OnUpdate: EventSourceUpdate,
			Target:   map[string]string{"method": http.MethodPut, "path": "/v1/sources/my-source", "resource_type": ResourceTypeSource, "resource_name": "my-source"},
		}

		// The inner handler reads the body to verify it was restored.
		var innerBody []byte
		inner := withRouteInfo(routeInfo, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			innerBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusCreated)
		}))
		handler := Middleware(cfg, auditRec)(inner)

		body := `{"name":"my-source","type":"git"}`
		req := httptest.NewRequest(http.MethodPut, "/v1/sources/my-source", strings.NewReader(body))
		req = asUser(req, "user")

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusCreated, rec.Code)
		// Body should be restored for the inner handler.
		assert.Equal(t, body, string(innerBody))
		// Body should appear in audit log.
		assert.Contains(t, buf.String(), "my-source")
	})

	t.Run("does not capture body for GET requests", func(t *testing.T) {
		t.Parallel()

		var buf bytes.Buffer
		auditRec := newTestRecorder(&buf)

		cfg := &config.AuditConfig{
			Enabled:            true,
			IncludeRequestData: true,
		}

		routeInfo := &RouteInfo{
			EventType: EventSourceRead,
			Target:    map[string]string{"method": http.MethodGet, "path": "/v1/sources/my-source", "resource_type": ResourceTypeSource, "resource_name": "my-source"},
		}
		inner := withRouteInfo(routeInfo, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		handler := Middleware(cfg, auditRec)(inner)

		req := httptest.NewRequest(http.MethodGet, "/v1/sources/my-source", strings.NewReader(`{"ignored":true}`))
		req = asUser(req, "user")

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		logOutput := buf.String()
		assert.Contains(t, logOutput, "audit_event")
		// GET body should not appear in the data field.
		assert.NotContains(t, logOutput, "ignored")
	})

	t.Run("does not capture body when IncludeRequestData is false", func(t *testing.T) {
		t.Parallel()

		var buf bytes.Buffer
		auditRec := newTestRecorder(&buf)

		cfg := &config.AuditConfig{
			Enabled:            true,
			IncludeRequestData: false,
		}

		routeInfo := &RouteInfo{
			OnCreate: EventSourceCreate,
			OnUpdate: EventSourceUpdate,
			Target:   map[string]string{"method": http.MethodPut, "path": "/v1/sources/my-source", "resource_type": ResourceTypeSource, "resource_name": "my-source"},
		}
		inner := withRouteInfo(routeInfo, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusCreated)
		}))
		handler := Middleware(cfg, auditRec)(inner)

		body := `{"name":"secret","type":"git"}`
		req := httptest.NewRequest(http.MethodPut, "/v1/sources/my-source", strings.NewReader(body))
		req = asUser(req, "user")

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		logOutput := buf.String()
		assert.Contains(t, logOutput, "audit_event")
		assert.NotContains(t, logOutput, "secret")
	})
}

func TestMiddleware_EventTypeFiltering(t *testing.T) {
	t.Parallel()

	t.Run("whitelist allows only listed types", func(t *testing.T) {
		t.Parallel()

		var buf bytes.Buffer
		auditRec := newTestRecorder(&buf)

		cfg := &config.AuditConfig{
			Enabled:    true,
			EventTypes: []string{EventSourceCreate},
		}

		routeInfo := &RouteInfo{
			OnCreate: EventSourceCreate,
			OnUpdate: EventSourceUpdate,
			Target:   map[string]string{"method": http.MethodPut, "path": "/v1/sources/my-source", "resource_type": ResourceTypeSource, "resource_name": "my-source"},
		}
		inner := withRouteInfo(routeInfo, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			// Returns 200, so event type resolves to source.update (not in whitelist).
			w.WriteHeader(http.StatusOK)
		}))
		handler := Middleware(cfg, auditRec)(inner)

		req := httptest.NewRequest(http.MethodPut, "/v1/sources/my-source", nil)
		req = asUser(req, "user")

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		assert.NotContains(t, buf.String(), "audit_event")
	})

	t.Run("whitelist passes matching types", func(t *testing.T) {
		t.Parallel()

		var buf bytes.Buffer
		auditRec := newTestRecorder(&buf)

		cfg := &config.AuditConfig{
			Enabled:    true,
			EventTypes: []string{EventSourceCreate},
		}

		routeInfo := &RouteInfo{
			OnCreate: EventSourceCreate,
			OnUpdate: EventSourceUpdate,
			Target:   map[string]string{"method": http.MethodPut, "path": "/v1/sources/my-source", "resource_type": ResourceTypeSource, "resource_name": "my-source"},
		}
		inner := withRouteInfo(routeInfo, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			// Returns 201, so event type resolves to source.create (in whitelist).
			w.WriteHeader(http.StatusCreated)
		}))
		handler := Middleware(cfg, auditRec)(inner)

		req := httptest.NewRequest(http.MethodPut, "/v1/sources/my-source", nil)
		req = asUser(req, "user")

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		assert.Contains(t, buf.String(), "audit_event")
	})

	t.Run("blacklist excludes listed types", func(t *testing.T) {
		t.Parallel()

		var buf bytes.Buffer
		auditRec := newTestRecorder(&buf)

		cfg := &config.AuditConfig{
			Enabled:           true,
			ExcludeEventTypes: []string{EventSourceUpdate},
		}

		routeInfo := &RouteInfo{
			OnCreate: EventSourceCreate,
			OnUpdate: EventSourceUpdate,
			Target:   map[string]string{"method": http.MethodPut, "path": "/v1/sources/my-source", "resource_type": ResourceTypeSource, "resource_name": "my-source"},
		}
		inner := withRouteInfo(routeInfo, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		handler := Middleware(cfg, auditRec)(inner)

		req := httptest.NewRequest(http.MethodPut, "/v1/sources/my-source", nil)
		req = asUser(req, "user")

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		assert.NotContains(t, buf.String(), "audit_event")
	})

	t.Run("blacklist takes precedence over whitelist", func(t *testing.T) {
		t.Parallel()

		var buf bytes.Buffer
		auditRec := newTestRecorder(&buf)

		cfg := &config.AuditConfig{
			Enabled:           true,
			EventTypes:        []string{EventSourceUpdate},
			ExcludeEventTypes: []string{EventSourceUpdate},
		}

		routeInfo := &RouteInfo{
			OnCreate: EventSourceCreate,
			OnUpdate: EventSourceUpdate,
			Target:   map[string]string{"method": http.MethodPut, "path": "/v1/sources/my-source", "resource_type": ResourceTypeSource, "resource_name": "my-source"},
		}
		inner := withRouteInfo(routeInfo, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		handler := Middleware(cfg, auditRec)(inner)

		req := httptest.NewRequest(http.MethodPut, "/v1/sources/my-source", nil)
		req = asUser(req, "user")

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		assert.NotContains(t, buf.String(), "audit_event")
	})
}

// --- RefusalMiddleware tests ---

func TestRefusalMiddleware_Disabled(t *testing.T) {
	t.Parallel()

	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})

	tests := []struct {
		name string
		cfg  *config.AuditConfig
		rec  *Recorder
	}{
		{name: "nil config", cfg: nil, rec: newTestRecorder(&bytes.Buffer{})},
		{name: "disabled config", cfg: &config.AuditConfig{Enabled: false}, rec: newTestRecorder(&bytes.Buffer{})},
		{name: "nil recorder", cfg: enabledConfig(), rec: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			handler := RefusalMiddleware(tt.cfg, tt.rec)(inner)
			req := httptest.NewRequest(http.MethodGet, "/v1/sources", nil)
			rec := httptest.NewRecorder()

			handler.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusUnauthorized, rec.Code)
		})
	}
}

func TestRefusalMiddleware_Emits401Event(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		mark       string
		wantReason string
	}{
		{name: "unmarked 401 is unauthenticated", wantReason: "unauthenticated"},
		{name: "missing token", mark: ReasonMissingToken, wantReason: "missing_token"},
		{name: "invalid token", mark: ReasonInvalidToken, wantReason: "invalid_token"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var buf bytes.Buffer
			auditRec := newTestRecorder(&buf)
			handler := RefusalMiddleware(enabledConfig(), auditRec)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tt.mark != "" {
					MarkAuthenticationRefusal(r.Context(), tt.mark, audit.Target{})
				}
				w.WriteHeader(http.StatusUnauthorized)
			}))

			req := httptest.NewRequest(http.MethodGet, "/v1/sources", nil)
			req.RemoteAddr = "10.0.0.1:12345"
			handler.ServeHTTP(httptest.NewRecorder(), req)

			event := decodeLine(t, &buf)
			assert.Equal(t, EventRequestAuthenticate, event["type"])
			assert.Equal(t, "denied", event["outcome"])
			assert.Equal(t, ComponentRegistryAPI, event["component"])
			assert.Equal(t, map[string]any{"principal_kind": "anonymous"}, event["subjects"])
			assert.Equal(t, map[string]any{"type": "endpoint", "id": "GET /v1/sources", "method": "GET", "path": "/v1/sources"},
				event["target"])
			assert.Equal(t, tt.wantReason, event["metadata"].(map[string]any)["extra"].(map[string]any)["reason"])
			source := event["source"].(map[string]any)
			assert.Equal(t, "local", source["type"], "a refusal never records the client address")
			assert.NotContains(t, buf.String(), "10.0.0.1")
		})
	}
}

func TestRefusalMiddleware_SkipsNon401(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		status int
	}{
		{name: "200 OK", status: http.StatusOK},
		{name: "403 Forbidden", status: http.StatusForbidden},
		{name: "500 Internal", status: http.StatusInternalServerError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var buf bytes.Buffer
			auditRec := newTestRecorder(&buf)

			handler := RefusalMiddleware(enabledConfig(), auditRec)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
			}))

			req := httptest.NewRequest(http.MethodGet, "/v1/sources", nil)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			assert.Empty(t, buf.String(), "an unmarked non-401 status is not a refusal")
		})
	}
}

func TestRefusalMiddleware_IncludesRequestID(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	auditRec := newTestRecorder(&buf)

	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})
	handler := RequestIDMiddleware(RefusalMiddleware(enabledConfig(), auditRec)(inner))

	req := httptest.NewRequest(http.MethodGet, "/v1/sources", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	event := decodeLine(t, &buf)
	assert.Equal(t, EventRequestAuthenticate, event["type"])
	extra := event["metadata"].(map[string]any)["extra"].(map[string]any)
	require.NotEmpty(t, rec.Header().Get(RequestIDHeader))
	assert.Equal(t, rec.Header().Get(RequestIDHeader), extra["request_id"])
}

func TestRefusalMiddleware_EventFiltering(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	auditRec := newTestRecorder(&buf)

	cfg := &config.AuditConfig{
		Enabled:           true,
		ExcludeEventTypes: []string{EventRequestAuthenticate},
	}

	handler := RefusalMiddleware(cfg, auditRec)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))

	req := httptest.NewRequest(http.MethodGet, "/v1/sources", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	assert.Empty(t, buf.String(), "excluded event type should not produce audit events")
}

// --- Helper function tests ---

func TestIsMutating(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		method   string
		expected bool
	}{
		{name: "POST is mutating", method: http.MethodPost, expected: true},
		{name: "PUT is mutating", method: http.MethodPut, expected: true},
		{name: "DELETE is mutating", method: http.MethodDelete, expected: true},
		{name: "GET is not mutating", method: http.MethodGet, expected: false},
		{name: "HEAD is not mutating", method: http.MethodHead, expected: false},
		{name: "PATCH is not mutating", method: http.MethodPatch, expected: false},
		{name: "OPTIONS is not mutating", method: http.MethodOptions, expected: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.expected, isMutating(tt.method))
		})
	}
}

func TestIsEventAllowed(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		eventType string
		whitelist []string
		blacklist []string
		expected  bool
	}{
		{
			name:      "empty whitelist and blacklist allows all",
			eventType: EventSourceCreate,
			expected:  true,
		},
		{
			name:      "whitelist match allows event",
			eventType: EventSourceCreate,
			whitelist: []string{EventSourceCreate, EventSourceDelete},
			expected:  true,
		},
		{
			name:      "whitelist miss blocks event",
			eventType: EventSourceUpdate,
			whitelist: []string{EventSourceCreate, EventSourceDelete},
			expected:  false,
		},
		{
			name:      "blacklist match blocks event",
			eventType: EventSourceUpdate,
			blacklist: []string{EventSourceUpdate},
			expected:  false,
		},
		{
			name:      "blacklist miss allows event",
			eventType: EventSourceCreate,
			blacklist: []string{EventSourceUpdate},
			expected:  true,
		},
		{
			name:      "blacklist takes precedence over whitelist",
			eventType: EventSourceCreate,
			whitelist: []string{EventSourceCreate},
			blacklist: []string{EventSourceCreate},
			expected:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.expected, isEventAllowed(tt.eventType, tt.whitelist, tt.blacklist))
		})
	}
}

func TestCaptureRequestBody(t *testing.T) {
	t.Parallel()

	t.Run("captures body and restores for downstream", func(t *testing.T) {
		t.Parallel()

		body := `{"name":"test","type":"git"}`
		req := httptest.NewRequest(http.MethodPut, "/v1/sources/test", strings.NewReader(body))

		captured := captureRequestBody(req, 1024)
		assert.Equal(t, body, string(captured))

		// Verify body is still readable by downstream.
		remaining, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		assert.Equal(t, body, string(remaining))
	})

	t.Run("respects size limit", func(t *testing.T) {
		t.Parallel()

		body := strings.Repeat("a", 100)
		req := httptest.NewRequest(http.MethodPut, "/v1/sources/test", strings.NewReader(body))

		captured := captureRequestBody(req, 10)
		assert.Len(t, captured, 10)

		// Body should be fully restored for downstream (captured + remaining).
		restored, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		assert.Equal(t, body, string(restored))
	})

	t.Run("nil body returns nil", func(t *testing.T) {
		t.Parallel()

		req := httptest.NewRequest(http.MethodPut, "/v1/sources/test", nil)
		// httptest.NewRequest sets Body to http.NoBody, override to nil.
		req.Body = nil

		captured := captureRequestBody(req, 1024)
		assert.Nil(t, captured)
	})

	t.Run("empty body returns nil", func(t *testing.T) {
		t.Parallel()

		req := httptest.NewRequest(http.MethodPut, "/v1/sources/test", strings.NewReader(""))

		captured := captureRequestBody(req, 1024)
		assert.Nil(t, captured)
	})
}

func TestMiddleware_SubjectsFromActor(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		actor          *audit.Actor
		expectSubjects map[string]any
	}{
		{
			name: "no actor writes no event",
		},
		{
			name:           "user with an id only",
			actor:          new(audit.NewUserActor("user-1", testIssuer)),
			expectSubjects: map[string]any{"user_id": "user-1", "principal_kind": "user", "issuer": testIssuer},
		},
		{
			name:  "user with a display name",
			actor: new(audit.NewUserActor("user-2", testIssuer, audit.WithActorDisplayName("Alice Example"))),
			expectSubjects: map[string]any{
				"user_id": "user-2", "principal_kind": "user", "issuer": testIssuer, "user": "Alice Example",
			},
		},
		{
			name: "service account",
			actor: new(audit.NewServiceAccountActor("svc-1",
				audit.WithActorIssuer(testIssuer), audit.WithActorClientID("ci"))),
			expectSubjects: map[string]any{
				"user_id": "svc-1", "principal_kind": "service_account", "issuer": testIssuer, "client_id": "ci",
			},
		},
		{
			name:  "invalid actor writes no event",
			actor: new(audit.NewUserActor("", testIssuer)),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var buf bytes.Buffer
			info := &RouteInfo{EventType: EventSourceRead, Target: map[string]string{"method": http.MethodGet, "path": "/v1/sources/s"}}
			handler := Middleware(enabledConfig(), newTestRecorder(&buf))(withRouteInfo(info,
				http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })))

			req := httptest.NewRequest(http.MethodGet, "/v1/sources/s", nil)
			if tt.actor != nil {
				req = req.WithContext(audit.ContextWithActor(req.Context(), *tt.actor))
			}
			handler.ServeHTTP(httptest.NewRecorder(), req)

			if tt.expectSubjects == nil {
				assert.Empty(t, buf.String())
				return
			}
			assert.Equal(t, tt.expectSubjects, decodeLine(t, &buf)["subjects"])
		})
	}
}

func TestMiddleware_UnannotatedRouteSkips(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	auditRec := newTestRecorder(&buf)

	// Running through the middleware without any audited* wrapper means
	// no RouteInfo is injected, so no audit event should be emitted.
	handler := Middleware(enabledConfig(), auditRec)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodPut, "/v1/unknown", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	assert.Empty(t, buf.String())
}

// --- Logger tests ---

func TestLogger_NewLoggerStdout(t *testing.T) {
	t.Parallel()

	l, err := NewLogger(slog.DiscardHandler, enabledConfig(), nil)
	require.NoError(t, err)
	require.NotNil(t, l)
	assert.NotNil(t, l.Slog())

	// Close should be a no-op for stdout.
	assert.NoError(t, l.Close())
}

func TestLogger_NewLoggerFile(t *testing.T) {
	t.Parallel()

	tmpFile := t.TempDir() + "/audit.log"

	l, err := NewLogger(slog.DiscardHandler, &config.AuditConfig{Enabled: true, LogFile: tmpFile}, nil)
	require.NoError(t, err)
	require.NotNil(t, l)
	assert.NotNil(t, l.Slog())

	// Write at the audit level (which the handler accepts) to verify the file is usable.
	l.Slog().Log(t.Context(), audit.LevelAudit, "test audit message")

	// Verify the file was created and has content.
	info, err := os.Stat(tmpFile)
	require.NoError(t, err)
	assert.Greater(t, info.Size(), int64(0))

	// Close should work and not error.
	assert.NoError(t, l.Close())
}

func TestLogger_RendersAuditLevelAsString(t *testing.T) {
	t.Parallel()

	tmpFile := t.TempDir() + "/audit.log"

	l, err := NewLogger(slog.DiscardHandler, &config.AuditConfig{Enabled: true, LogFile: tmpFile}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, l.Close()) })

	l.Slog().Log(t.Context(), audit.LevelAudit, "test audit message")

	data, err := os.ReadFile(tmpFile) //nolint:gosec // path is test-controlled
	require.NoError(t, err)

	var entry map[string]any
	require.NoError(t, json.Unmarshal(data, &entry))

	// The custom audit level must serialize as "AUDIT" rather than the default
	// "INFO+2" so log aggregators can filter on a named level. See issue #826.
	assert.Equal(t, "AUDIT", entry["level"])
}

func TestLogger_NewLoggerInvalidPath(t *testing.T) {
	t.Parallel()

	l, err := NewLogger(slog.DiscardHandler,
		&config.AuditConfig{Enabled: true, LogFile: "/nonexistent/directory/audit.log"}, nil)
	assert.Error(t, err)
	assert.Nil(t, l)
	assert.Contains(t, err.Error(), "failed to open audit log file")
}

func TestLogger_Close_NilCloser(t *testing.T) {
	t.Parallel()

	// A logger created for stdout has a nil closer.
	l := &Logger{
		logger: slog.New(slog.NewJSONHandler(io.Discard, nil)),
		closer: nil,
	}
	assert.NoError(t, l.Close())
}

// --- Integration-level log content verification ---

func TestMiddleware_LogOutputIsValidJSON(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	auditRec := newTestRecorder(&buf)

	routeInfo := &RouteInfo{
		OnCreate: EventSourceCreate,
		OnUpdate: EventSourceUpdate,
		Target:   map[string]string{"method": http.MethodPut, "path": "/v1/sources/my-source", "resource_type": ResourceTypeSource, "resource_name": "my-source"},
	}
	inner := withRouteInfo(routeInfo, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	handler := Middleware(enabledConfig(), auditRec)(inner)

	req := httptest.NewRequest(http.MethodPut, "/v1/sources/my-source", nil)
	req = asUser(req, "user-1")

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	logOutput := buf.String()
	require.NotEmpty(t, logOutput, "expected audit log output")

	// Each line should be valid JSON.
	for _, line := range strings.Split(strings.TrimSpace(logOutput), "\n") {
		if line == "" {
			continue
		}
		var parsed map[string]any
		err := json.Unmarshal([]byte(line), &parsed)
		assert.NoError(t, err, "log line should be valid JSON: %s", line)
	}
}

func TestAuditMiddleware_FailedUpsertKeepsCreateType(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		existed     *bool
		status      int
		wantType    string
		wantOutcome string
		wantReason  string
	}{
		{name: "create that fails with 409 stays a create", existed: new(false), status: http.StatusConflict,
			wantType: EventSourceCreate, wantOutcome: "failure", wantReason: "conflict"},
		{name: "update that fails stays an update", existed: new(true), status: http.StatusBadRequest,
			wantType: EventSourceUpdate, wantOutcome: "failure", wantReason: "invalid_request"},
		{name: "201 is a create", status: http.StatusCreated, wantType: EventSourceCreate, wantOutcome: "success"},
		{name: "200 is an update", existed: new(true), status: http.StatusOK,
			wantType: EventSourceUpdate, wantOutcome: "success"},
		{name: "failure the handler did not resolve is an update", status: http.StatusBadRequest,
			wantType: EventSourceUpdate, wantOutcome: "failure", wantReason: "invalid_request"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var buf bytes.Buffer
			info := &RouteInfo{
				OnCreate: EventSourceCreate, OnUpdate: EventSourceUpdate,
				Target: map[string]string{"method": http.MethodPut, "path": "/v1/sources/s", "resource_type": ResourceTypeSource, "resource_name": "s"},
			}
			inner := withRouteInfo(info, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tt.existed != nil {
					RecordUpsertExisted(r.Context(), *tt.existed)
				}
				w.WriteHeader(tt.status)
			}))
			Middleware(enabledConfig(), newTestRecorder(&buf))(inner).ServeHTTP(httptest.NewRecorder(),
				asUser(httptest.NewRequest(http.MethodPut, "/v1/sources/s", nil), "user-1"))

			event := decodeLine(t, &buf)
			assert.Equal(t, tt.wantType, event["type"])
			assert.Equal(t, tt.wantOutcome, event["outcome"])
			extra := event["metadata"].(map[string]any)["extra"].(map[string]any)
			if tt.wantReason != "" {
				assert.Equal(t, tt.wantReason, extra["reason"])
			} else {
				assert.NotContains(t, extra, "reason")
			}
		})
	}
}

func TestAuditMiddleware_AnonymousReadNotAudited(t *testing.T) {
	t.Parallel()

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })

	var buf bytes.Buffer
	auditRec := NewRecorder(newTestLogger(&buf), mp)
	info := &RouteInfo{EventType: EventServerList, Target: map[string]string{
		"method": http.MethodGet, "path": "/registry/main/v0.1/servers", "resource_type": ResourceTypeServer, "registry_name": "main",
	}}
	inner := withRouteInfo(info, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"servers":[]}`))
	}))
	rec := httptest.NewRecorder()
	Middleware(enabledConfig(), auditRec)(inner).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/registry/main/v0.1/servers", nil))

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.JSONEq(t, `{"servers":[]}`, rec.Body.String(), "the read is served")
	assert.Empty(t, buf.String(), "a request with no actor writes no audit line")
	assert.Zero(t, counterTotal(t, reader, audit.EventErrorsMetricName), "a skipped request is not a builder error")
}

func TestAuditMiddleware_PayloadCutUnderLineLimit(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	cfg := &config.AuditConfig{Enabled: true, IncludeRequestData: true, MaxDataSize: 1 << 20}
	info := &RouteInfo{EventType: EventEntryPublish, Target: map[string]string{
		"method": http.MethodPost, "path": "/v1/entries", "resource_type": ResourceTypeEntry,
	}}
	var served []byte
	inner := withRouteInfo(info, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusCreated)
	}))
	body := `{"description":"` + strings.Repeat("x", 40000) + `"}`
	req := asUser(httptest.NewRequest(http.MethodPost, "/v1/entries", strings.NewReader(body)), "user-1")
	RequestIDMiddleware(Middleware(cfg, newTestRecorder(&buf))(inner)).ServeHTTP(httptest.NewRecorder(), req)

	assert.Equal(t, body, string(served), "the handler reads the whole body")
	assert.LessOrEqual(t, buf.Len(), audit.MaxLineBytes, "the line stays within the line limit")
	event := decodeLine(t, &buf)
	assert.Equal(t, EventEntryPublish, event["type"])
	data, ok := event["data"].(string)
	require.True(t, ok, "a cut payload is kept as a string of its leading bytes")
	assert.True(t, strings.HasPrefix(body, data))
	assert.Less(t, len(data), len(body))
	extra := event["metadata"].(map[string]any)["extra"].(map[string]any)
	assert.Contains(t, extra, "truncated", "the cut is recorded")
	audittest.NewChecker(audittest.WithLegacyTypes(LegacyEventTypes()...)).AssertConforms(t, buf.Bytes())
}

// counterTotal returns the sum of every data point of the counter name.
func counterTotal(t *testing.T, reader *sdkmetric.ManualReader, name string) int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	var total int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			require.True(t, ok)
			for _, dp := range sum.DataPoints {
				total += dp.Value
			}
		}
	}
	return total
}
