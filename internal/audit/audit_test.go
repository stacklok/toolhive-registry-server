package audit

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stacklok/toolhive-core/audit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOutcomeFromStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		status   int
		expected string
	}{
		{name: "200 OK is success", status: http.StatusOK, expected: audit.OutcomeSuccess},
		{name: "201 Created is success", status: http.StatusCreated, expected: audit.OutcomeSuccess},
		{name: "204 No Content is success", status: http.StatusNoContent, expected: audit.OutcomeSuccess},
		{name: "299 is success", status: 299, expected: audit.OutcomeSuccess},
		{name: "400 Bad Request is failure", status: http.StatusBadRequest, expected: audit.OutcomeFailure},
		{name: "401 Unauthorized is failure", status: http.StatusUnauthorized, expected: audit.OutcomeFailure},
		{name: "403 Forbidden is denied", status: http.StatusForbidden, expected: audit.OutcomeDenied},
		{name: "404 Not Found is failure", status: http.StatusNotFound, expected: audit.OutcomeFailure},
		{name: "409 Conflict is failure", status: http.StatusConflict, expected: audit.OutcomeFailure},
		{name: "422 Unprocessable is failure", status: http.StatusUnprocessableEntity, expected: audit.OutcomeFailure},
		{name: "500 Internal Server Error is error", status: http.StatusInternalServerError, expected: audit.OutcomeError},
		{name: "502 Bad Gateway is error", status: http.StatusBadGateway, expected: audit.OutcomeError},
		{name: "503 Service Unavailable is error", status: http.StatusServiceUnavailable, expected: audit.OutcomeError},
		{name: "100 Continue is error (unexpected)", status: 100, expected: audit.OutcomeError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := OutcomeFromStatus(tt.status)
			assert.Equal(t, tt.expected, got)
		})
	}
}

func TestSourceFromRequest(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		xff         string // X-Forwarded-For header
		remoteAddr  string
		userAgent   string
		requestID   string // client X-Request-ID header
		expectValue string
		expectXFF   string // expected x_forwarded_for in extra
		expectUA    string // expected user_agent in extra
		expectReqID string // expected request_id in extra
	}{
		{
			name:        "RemoteAddr is always the primary source value",
			remoteAddr:  "192.168.1.1:12345",
			expectValue: "192.168.1.1:12345",
		},
		{
			name:        "X-Forwarded-For preserved in extra, RemoteAddr is value",
			xff:         "203.0.113.50, 70.41.3.18",
			remoteAddr:  "10.0.0.1:54321",
			expectValue: "10.0.0.1:54321",
			expectXFF:   "203.0.113.50, 70.41.3.18",
		},
		{
			name:        "User-Agent captured in extra",
			remoteAddr:  "10.0.0.1:54321",
			userAgent:   "curl/7.81.0",
			expectValue: "10.0.0.1:54321",
			expectUA:    "curl/7.81.0",
		},
		{
			name:        "User-Agent capped at maxUserAgentLen bytes",
			remoteAddr:  "10.0.0.1:54321",
			userAgent:   strings.Repeat("A", 600),
			expectValue: "10.0.0.1:54321",
			expectUA:    strings.Repeat("A", maxUserAgentLen),
		},
		{
			name:        "client X-Request-ID recorded as its claim",
			remoteAddr:  "10.0.0.1:54321",
			requestID:   "client-chosen",
			expectValue: "10.0.0.1:54321",
			expectReqID: "client-chosen",
		},
		{
			name:        "client X-Request-ID capped at maxClientRequestIDLen bytes",
			remoteAddr:  "10.0.0.1:54321",
			requestID:   strings.Repeat("r", 600),
			expectValue: "10.0.0.1:54321",
			expectReqID: strings.Repeat("r", maxClientRequestIDLen),
		},
		{
			name:        "no headers means no extra",
			remoteAddr:  "10.0.0.1:54321",
			expectValue: "10.0.0.1:54321",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			req, _ := http.NewRequest(http.MethodGet, "/v1/sources", nil)
			req.RemoteAddr = tt.remoteAddr
			if tt.xff != "" {
				req.Header.Set("X-Forwarded-For", tt.xff)
			}
			if tt.userAgent != "" {
				req.Header.Set("User-Agent", tt.userAgent)
			}
			if tt.requestID != "" {
				req.Header.Set("X-Request-Id", tt.requestID)
			}

			source := SourceFromRequest(req)
			assert.Equal(t, audit.SourceTypeNetwork, source.Type)
			assert.Equal(t, tt.expectValue, source.Value)

			if tt.expectXFF != "" {
				require.NotNil(t, source.Extra)
				assert.Equal(t, tt.expectXFF, source.Extra["x_forwarded_for"])
			}
			if tt.expectUA != "" {
				require.NotNil(t, source.Extra)
				assert.Equal(t, tt.expectUA, source.Extra["user_agent"])
			}
			if tt.expectReqID != "" {
				require.NotNil(t, source.Extra)
				assert.Equal(t, tt.expectReqID, source.Extra["request_id"])
			}
			if tt.expectXFF == "" && tt.expectUA == "" && tt.expectReqID == "" {
				assert.Nil(t, source.Extra)
			}
		})
	}
}

func TestSourceFromRequest_ForwardedForCapped(t *testing.T) {
	t.Parallel()

	// entries returns n distinct addresses joined with ", ".
	entries := func(from, n int) string {
		parts := make([]string, 0, n)
		for i := from; i < from+n; i++ {
			parts = append(parts, fmt.Sprintf("10.20.30.%d", i))
		}
		return strings.Join(parts, ", ")
	}
	// 43 entries of 12 bytes, joined, are 600 bytes. The last 240 bytes start
	// inside the 26th entry, so the claim keeps the last 17.
	long := entries(100, 43)
	require.Len(t, long, 600)
	// tailOf returns 19 entries of "10.0.0.100" followed by last, joined.
	tailOf := func(last string) string {
		return strings.Repeat("10.0.0.100, ", 19) + last
	}
	// 240 bytes of whole entries, and 239 bytes that the cut reaches with
	// only the separator's space before them.
	exact := tailOf("10.20.30.101")
	require.Len(t, exact, maxForwardedForLen)
	afterComma := tailOf("10.20.30.10")
	require.Len(t, afterComma, maxForwardedForLen-1)

	tests := []struct {
		name   string
		lines  []string
		expect string
	}{
		{
			name:   "short value is kept whole",
			lines:  []string{"203.0.113.50, 70.41.3.18"},
			expect: "203.0.113.50, 70.41.3.18",
		},
		{
			name:   "header lines are joined",
			lines:  []string{"203.0.113.50", "70.41.3.18, 10.0.0.2"},
			expect: "203.0.113.50, 70.41.3.18, 10.0.0.2",
		},
		{
			name:   "600 bytes keep the last whole entries within the cap",
			lines:  []string{long},
			expect: entries(126, 17),
		},
		{
			name:   "a cut at the start of an entry keeps that entry",
			lines:  []string{"192.0.2.1, " + exact},
			expect: exact,
		},
		{
			name:   "a cut between the comma and the space keeps the next entry",
			lines:  []string{"192.0.2.1, " + afterComma},
			expect: afterComma,
		},
		{
			name:   "a single entry over the cap keeps its last bytes",
			lines:  []string{strings.Repeat("x", 600)},
			expect: strings.Repeat("x", maxForwardedForLen),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			req := httptest.NewRequest(http.MethodGet, "/v1/sources", nil)
			req.RemoteAddr = "10.0.0.1:54321"
			for _, line := range tt.lines {
				req.Header.Add("X-Forwarded-For", line)
			}

			source := SourceFromRequest(req)
			assert.Equal(t, "10.0.0.1:54321", source.Value, "the source stays the remote address")
			require.NotNil(t, source.Extra)
			got, _ := source.Extra["x_forwarded_for"].(string)
			assert.Equal(t, tt.expect, got)
			assert.LessOrEqual(t, len(got), maxForwardedForLen)
			assert.True(t, strings.HasSuffix(strings.Join(tt.lines, ", "), got), "the claim keeps the tail")
		})
	}
}
