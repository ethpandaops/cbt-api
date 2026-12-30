package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ethpandaops/cbt-api/internal/config"
	"github.com/ethpandaops/cbt-api/internal/database"
)

const (
	prefix = "/api/v1/private/"
	issuer = "https://issuer.example/cbt-api/"

	audience = "aud"
	client   = "cbt-api"
	expiry   = "exp"
	groups   = "groups"
	other    = "other"
	party    = "azp"
)

func sign(t *testing.T, algorithm jose.SignatureAlgorithm, key any, claims map[string]any) string {
	t.Helper()

	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: algorithm, Key: key},
		(&jose.SignerOptions{}).WithHeader("kid", "key"))
	require.NoError(t, err)

	payload, err := json.Marshal(claims)
	require.NoError(t, err)

	signed, err := signer.Sign(payload)
	require.NoError(t, err)

	token, err := signed.CompactSerialize()
	require.NoError(t, err)

	return token
}

func newKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	return key
}

// claims returns the claims of a good token with changes applied. A nil value removes a claim.
func claims(changes map[string]any) map[string]any {
	result := map[string]any{
		"iss": issuer, audience: client, party: client, "sub": "someone",
		expiry: time.Now().Add(time.Hour).Unix(), groups: []string{"others", "readers"},
	}

	for name, value := range changes {
		if value == nil {
			delete(result, name)
		} else {
			result[name] = value
		}
	}

	return result
}

func request(t *testing.T, cfg config.AuthConfig, path, authorization string) *httptest.ResponseRecorder {
	t.Helper()

	client := NewClient(emptyDatabase{})
	handler := Middleware(cfg, prefix)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := client.Query(r.Context(), "SELECT 1"); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, http.NoBody)
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}

	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)

	return w
}

type emptyDatabase struct{ database.DatabaseClient }

func (emptyDatabase) Query(_ context.Context, _ string, _ ...any) (driver.Rows, error) {
	return nil, nil //nolint:nilnil // The tests only check whether a query was let through
}

func TestMiddleware(t *testing.T) {
	key := newKey(t)

	keys := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
			{Key: key.Public(), KeyID: "key", Algorithm: "RS256", Use: "sig"},
		}})
	}))
	defer keys.Close()

	cfg := config.AuthConfig{Issuer: issuer, JWKSURL: keys.URL, ClientID: client, Groups: []string{"admins", "readers"}}
	good := sign(t, jose.RS256, key, claims(nil))
	parts := strings.Split(good, ".")

	publicKey, err := json.Marshal(jose.JSONWebKey{Key: key.Public()})
	require.NoError(t, err)

	tests := []struct {
		name  string
		token string
		want  int
	}{
		{"valid", good, http.StatusOK},
		{"valid without azp", sign(t, jose.RS256, key, claims(map[string]any{party: nil})), http.StatusOK},
		{"several audiences", sign(t, jose.RS256, key, claims(map[string]any{audience: []string{other, client}})), http.StatusOK},
		{"expired", sign(t, jose.RS256, key, claims(map[string]any{expiry: time.Now().Add(-time.Minute).Unix()})), http.StatusUnauthorized},
		{"no expiry", sign(t, jose.RS256, key, claims(map[string]any{expiry: nil})), http.StatusUnauthorized},
		{"another audience", sign(t, jose.RS256, key, claims(map[string]any{audience: other, party: other})), http.StatusUnauthorized},
		{"issued to another client", sign(t, jose.RS256, key, claims(map[string]any{party: other})), http.StatusUnauthorized},
		{"another issuer", sign(t, jose.RS256, key, claims(map[string]any{"iss": "https://issuer.example/other/"})), http.StatusUnauthorized},
		{"another key", sign(t, jose.RS256, newKey(t), claims(nil)), http.StatusUnauthorized},
		{"public key as HMAC secret", sign(t, jose.HS256, publicKey, claims(nil)), http.StatusUnauthorized},
		{"unsigned", "eyJhbGciOiJub25lIn0." + parts[1] + ".", http.StatusUnauthorized},
		{"not a token", "abc", http.StatusUnauthorized},
		{"other groups", sign(t, jose.RS256, key, claims(map[string]any{groups: []string{"others"}})), http.StatusForbidden},
		{"no groups", sign(t, jose.RS256, key, claims(map[string]any{groups: nil})), http.StatusForbidden},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := request(t, cfg, prefix+"fct_example", "Bearer "+tt.token)
			assert.Equal(t, tt.want, w.Code)
			assert.Equal(t, "private, no-store", w.Header().Get("Cache-Control"))
		})
	}

	assert.Equal(t, http.StatusUnauthorized, request(t, cfg, prefix+"fct_example", "").Code)
	assert.Equal(t, http.StatusUnauthorized, request(t, cfg, prefix+"fct_example", good).Code)

	// The keys can't be fetched.
	down := cfg
	down.JWKSURL = "http://127.0.0.1:1"
	assert.Equal(t, http.StatusUnauthorized, request(t, down, prefix+"fct_example", "Bearer "+good).Code)

	// Every field is needed.
	for _, incomplete := range []config.AuthConfig{
		{},
		{JWKSURL: keys.URL, ClientID: client, Groups: cfg.Groups},
		{Issuer: issuer, ClientID: client, Groups: cfg.Groups},
		{Issuer: issuer, JWKSURL: keys.URL, Groups: cfg.Groups},
		{Issuer: issuer, JWKSURL: keys.URL, ClientID: client},
	} {
		assert.Equal(t, http.StatusServiceUnavailable, request(t, incomplete, prefix+"fct_example", "Bearer "+good).Code)
	}
}

// A request that the middleware doesn't check can't query, even with a valid header.
func TestClientNeedsAVerifiedToken(t *testing.T) {
	_, err := NewClient(emptyDatabase{}).Query(t.Context(), "SELECT 1")
	require.ErrorIs(t, err, errNotAuthenticated)
}
