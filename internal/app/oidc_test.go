package app

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"

	"github.com/stacklok/toolhive-registry-server/internal/config"
)

const (
	testTokenAudience = "registry"
	testTokenKeyID    = "test-key"
)

// testIssuer is an OAuth issuer that serves its JWKS and signs tokens.
type testIssuer struct {
	*httptest.Server
	key *rsa.PrivateKey
}

func newTestIssuer(t *testing.T) *testIssuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	iss := &testIssuer{key: key}
	iss.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]any{{
			"kty": "RSA", "use": "sig", "alg": "RS256", "kid": testTokenKeyID,
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}}})
	}))
	t.Cleanup(iss.Close)
	return iss
}

// authConfig returns an OAuth config that trusts the issuer's tokens.
func (iss *testIssuer) authConfig() *config.AuthConfig {
	return &config.AuthConfig{
		Mode:              config.AuthModeOAuth,
		InsecureAllowHTTP: true,
		OAuth: &config.OAuthConfig{Providers: []config.OAuthProviderConfig{{
			Name: "test", IssuerURL: iss.URL, JwksUrl: iss.URL + "/jwks", Audience: testTokenAudience, AllowPrivateIP: true,
		}}},
	}
}

// token returns a signed token with claims, plus the issuer, audience and
// lifetime claims a valid token needs.
func (iss *testIssuer) token(t *testing.T, claims jwt.MapClaims) string {
	t.Helper()
	all := jwt.MapClaims{
		"iss": iss.URL, "aud": testTokenAudience,
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
	}
	for k, v := range claims {
		all[k] = v
	}
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, all)
	token.Header["kid"] = testTokenKeyID
	signed, err := token.SignedString(iss.key)
	require.NoError(t, err)
	return signed
}

// bearer returns the Authorization header for token.
func bearer(token string) http.Header {
	return http.Header{"Authorization": {"Bearer " + token}}
}
