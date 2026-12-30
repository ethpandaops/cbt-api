package server

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/go-jose/go-jose/v4"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ethpandaops/cbt-api/internal/config"
	"github.com/ethpandaops/cbt-api/internal/database"
	"github.com/ethpandaops/cbt-api/internal/handlers"
)

var (
	errRecorded   = errors.New("recorded")
	pathParameter = regexp.MustCompile(`\{[^}]+\}`)
)

// recorder is a database that only records the queries it gets.
type recorder struct {
	database.DatabaseClient

	queries []string
}

func (r *recorder) Query(_ context.Context, query string, _ ...any) (driver.Rows, error) {
	r.queries = append(r.queries, query)

	return nil, errRecorded
}

// requiredFilter returns a query string that satisfies the operation's required filters.
func requiredFilter(t *testing.T, path string) string {
	t.Helper()

	spec, err := handlers.GetSwagger()
	require.NoError(t, err)

	for _, parameter := range spec.Paths.Value(path).Get.Parameters {
		if strings.HasSuffix(parameter.Value.Name, "_eq") && parameter.Value.Extensions["x-required-group"] != nil {
			return "?" + parameter.Value.Name + "=1"
		}
	}

	return ""
}

// TestPrivateEndpoints calls every generated endpoint. A private one must read nothing without a token, and only the
// private database with one. A public one must read only the public database.
func TestPrivateEndpoints(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	keys := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
			{Key: key.Public(), KeyID: "key", Algorithm: "RS256", Use: "sig"},
		}})
	}))
	defer keys.Close()

	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, (&jose.SignerOptions{}).WithHeader("kid", "key"))
	require.NoError(t, err)

	payload, err := json.Marshal(map[string]any{
		"iss": "https://issuer.example/", "aud": "cbt-api", "exp": time.Now().Add(time.Hour).Unix(), "groups": []string{"readers"},
	})
	require.NoError(t, err)

	signed, err := signer.Sign(payload)
	require.NoError(t, err)

	token, err := signed.CompactSerialize()
	require.NoError(t, err)

	logger := logrus.New()
	logger.SetOutput(io.Discard)

	cfg := &config.Config{
		API: config.APIConfig{BasePath: "/api/v1"},
		ClickHouse: config.ClickHouseConfig{
			Database: "example",
			Private:  config.PrivateConfig{Database: "private_example"},
		},
		Auth: config.AuthConfig{
			Issuer: "https://issuer.example/", JWKSURL: keys.URL, ClientID: "cbt-api", Groups: []string{"readers"},
		},
		Headers: config.HeadersConfig{Policies: []config.HeaderPolicy{
			{Name: "all", PathPattern: ".*", Headers: map[string]string{"Cache-Control": "public, max-age=60"}},
		}},
	}

	spec, err := handlers.GetSwagger()
	require.NoError(t, err)

	for path := range spec.Paths.Map() {
		private := strings.HasPrefix(path, "/api/v1/private/")
		target := pathParameter.ReplaceAllString(path, "1") + requiredFilter(t, path)

		call := func(token string, serve *recorder) (*httptest.ResponseRecorder, *recorder, *recorder) {
			publicDB, privateDB := &recorder{}, serve

			var client database.DatabaseClient
			if privateDB != nil {
				client = privateDB
			}

			handler, err := newHandler(cfg, publicDB, client, logger)
			require.NoError(t, err)

			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, http.NoBody)
			if token != "" {
				r.Header.Set("Authorization", "Bearer "+token)
			}

			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)

			return w, publicDB, privateDB
		}

		if !private {
			for _, privateDB := range []*recorder{{}, nil} {
				w, publicDB, _ := call("", privateDB)
				assert.Len(t, publicDB.queries, 1, path)
				assert.NotContains(t, strings.Join(publicDB.queries, ""), "private_example", path)
				assert.Equal(t, []string{"public, max-age=60"}, w.Header().Values("Cache-Control"), path)
			}

			continue
		}

		w, publicDB, privateDB := call("", &recorder{})
		assert.Equal(t, http.StatusUnauthorized, w.Code, path)
		assert.Empty(t, publicDB.queries, path)
		assert.Empty(t, privateDB.queries, path)
		assert.Equal(t, []string{"private, no-store"}, w.Header().Values("Cache-Control"), path)

		w, publicDB, privateDB = call(token, &recorder{})
		assert.Empty(t, publicDB.queries, path)
		require.Len(t, privateDB.queries, 1, "%s: %s", path, w.Body)
		assert.Contains(t, privateDB.queries[0], "private_example", path)
		assert.Equal(t, []string{"private, no-store"}, w.Header().Values("Cache-Control"), path)

		w, _, _ = call(token, nil)
		assert.Equal(t, http.StatusServiceUnavailable, w.Code, path)
	}
}
