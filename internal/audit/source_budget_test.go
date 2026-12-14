package audit

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stacklok/toolhive-core/audit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSourceClaims_FitEventBuilder builds events through the toolhive-core
// builder, which bounds source.extra, and checks the client's claims reach
// the event as SourceFromRequest recorded them: none cut or dropped there.
func TestSourceClaims_FitEventBuilder(t *testing.T) {
	t.Parallel()

	addresses := func(n int) string {
		parts := make([]string, 0, n)
		for i := range n {
			parts = append(parts, fmt.Sprintf("10.0.0.%d", i+1))
		}
		return strings.Join(parts, ", ")
	}

	tests := []struct {
		name      string
		xff       string
		userAgent string
		requestID string
		xffSuffix string
	}{
		{
			name:      "a long X-Forwarded-For keeps the entry the nearest proxy appended",
			xff:       addresses(60) + ", 203.0.113.7",
			userAgent: "curl/8.7.1",
			xffSuffix: ", 203.0.113.7",
		},
		{
			name:      "long client headers leave room for X-Forwarded-For",
			xff:       "203.0.113.7",
			userAgent: strings.Repeat("b", 220),
			requestID: strings.Repeat("a", 250),
			xffSuffix: "203.0.113.7",
		},
		{
			name:      "every claim over its cap",
			xff:       addresses(80) + ", 203.0.113.7",
			userAgent: strings.Repeat("b", 600),
			requestID: strings.Repeat("a", 600),
			xffSuffix: ", 203.0.113.7",
		},
		{
			name:      "claims whose characters JSON escapes",
			xff:       strings.Repeat("<", 300) + ", 203.0.113.7",
			userAgent: strings.Repeat(`"`, 600),
			requestID: strings.Repeat("&", 600),
			xffSuffix: "203.0.113.7",
		},
		{
			name:      "multi-byte characters are cut at a rune boundary",
			xff:       strings.Repeat("ü", 200) + ", 203.0.113.7",
			userAgent: strings.Repeat("é", 200),
			requestID: strings.Repeat("日", 100),
			xffSuffix: "203.0.113.7",
		},
	}

	builder := audit.NewEventBuilder(ComponentRegistryAPI)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			req := httptest.NewRequest(http.MethodPut, "/v1/registries/team-a", nil)
			req.Header.Set("X-Forwarded-For", tt.xff)
			req.Header.Set("User-Agent", tt.userAgent)
			if tt.requestID != "" {
				req.Header.Set(RequestIDHeader, tt.requestID)
			}
			source := SourceFromRequest(req)

			events, err := builder.NewEvent(context.Background(), "registry.create",
				audit.Target{Type: ResourceTypeRegistry, ID: "team-a"}, audit.OutcomeSuccess,
				audit.WithActor(audit.NewUserActor("00u1abcd", "https://issuer.example")),
				audit.WithSource(source))
			require.NoError(t, err)
			require.Len(t, events, 1)
			event := events[0]

			for key, value := range source.Extra {
				assert.True(t, utf8.ValidString(value.(string)), "%s is valid UTF-8", key)
			}
			assert.Equal(t, source.Extra, event.Source.Extra, "the builder keeps every claim as recorded")
			assert.NotContains(t, event.Metadata.Extra, audit.MetadataExtraKeyTruncated)
			got, _ := event.Source.Extra[sourceExtraKeyForwardedFor].(string)
			assert.True(t, strings.HasSuffix(got, tt.xffSuffix), "x_forwarded_for %q ends with %q", got, tt.xffSuffix)
		})
	}
}
