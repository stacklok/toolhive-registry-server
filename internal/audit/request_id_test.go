package audit

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRequestIDMiddleware_WrapsAuthRejection(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		clientID        string
		wantClientClaim any
	}{
		{name: "without a client id", clientID: "", wantClientClaim: nil},
		{name: "with a client id", clientID: "client-chosen", wantClientClaim: "client-chosen"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var buf bytes.Buffer
			logger := newTestLogger(&buf)
			rejectingAuth := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusUnauthorized)
			})
			handler := RequestIDMiddleware(AuthFailureMiddleware(enabledConfig(), logger)(rejectingAuth))

			req := httptest.NewRequest(http.MethodGet, "/v1/sources", nil)
			if tt.clientID != "" {
				req.Header.Set("X-Request-Id", tt.clientID)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			require.Equal(t, http.StatusUnauthorized, rec.Code)
			id := rec.Header().Get(RequestIDHeader)
			_, err := uuid.Parse(id)
			require.NoError(t, err, "the response carries a generated request id")

			var event map[string]any
			require.NoError(t, json.Unmarshal(buf.Bytes(), &event), buf.String())
			assert.Equal(t, EventAuthUnauthenticated, event["type"])
			assert.Equal(t, id, event["metadata"].(map[string]any)["extra"].(map[string]any)["request_id"])
			sourceExtra, _ := event["source"].(map[string]any)["extra"].(map[string]any)
			assert.Equal(t, tt.wantClientClaim, sourceExtra["request_id"])
		})
	}
}

func TestRequestIDMiddleware_UniquePerRequest(t *testing.T) {
	t.Parallel()

	handler := RequestIDMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(RequestID(r.Context())))
	}))

	seen := map[string]bool{}
	for range 3 {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("X-Request-Id", "client-chosen")
		handler.ServeHTTP(rec, req)
		id := rec.Header().Get(RequestIDHeader)
		assert.Equal(t, id, rec.Body.String(), "the handler sees the id the response returns")
		assert.NotEqual(t, "client-chosen", id)
		seen[id] = true
	}
	assert.Len(t, seen, 3)
}
