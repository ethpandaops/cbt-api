package server

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/getkin/kin-openapi/openapi3"
	"github.com/go-jose/go-jose/v4"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ethpandaops/cbt-api/internal/config"
	"github.com/ethpandaops/cbt-api/internal/database"
	"github.com/ethpandaops/cbt-api/internal/handlers"
)

const notStored = "private, no-store"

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
func requiredFilter(operation *openapi3.Operation) string {
	for _, parameter := range operation.Parameters {
		if strings.HasSuffix(parameter.Value.Name, "_eq") && parameter.Value.Extensions["x-required-group"] != nil {
			return "?" + parameter.Value.Name + "=1"
		}
	}

	return ""
}

// tablesInPrivateDatabase returns the tables that make proto found in the private database, none when there is no such database.
func tablesInPrivateDatabase(t *testing.T) map[string]bool {
	t.Helper()

	tables := make(map[string]bool)

	list, err := os.ReadFile("../../.tables.private.txt")
	if errors.Is(err, fs.ErrNotExist) {
		return tables
	}

	require.NoError(t, err)

	for _, table := range strings.FieldsFunc(string(list), func(r rune) bool { return r == ',' || r == '\n' }) {
		tables[table] = true
	}

	return tables
}

// newTestServer returns the config and a valid token for a server whose issuer is a test server.
func newTestServer(t *testing.T) (*config.Config, string) {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	keys := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
			{Key: key.Public(), KeyID: "key", Algorithm: "RS256", Use: "sig"},
		}})
	}))
	t.Cleanup(keys.Close)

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

	return &config.Config{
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
	}, token
}

// TestPrivateEndpoints calls every generated endpoint. The endpoints of the tables in the private database must read
// nothing without a token, and only that database with one. The others must read only the public database.
func TestPrivateEndpoints(t *testing.T) {
	cfg, token := newTestServer(t)
	expected := tablesInPrivateDatabase(t)
	served := make(map[string]bool)

	logger := logrus.New()
	logger.SetOutput(io.Discard)

	spec, err := handlers.GetSwagger()
	require.NoError(t, err)

	publicDB, privateDB := &recorder{}, &recorder{}

	// The real spec has over a thousand paths and takes a second to load, so every path shares these handlers.
	handler, err := newHandler(cfg, publicDB, privateDB, logger)
	require.NoError(t, err)

	withoutPrivate, err := newHandler(cfg, publicDB, nil, logger)
	require.NoError(t, err)

	for path, item := range spec.Paths.Map() {
		target := pathParameter.ReplaceAllString(path, "1") + requiredFilter(item.Get)

		call := func(handler http.Handler, token string) *httptest.ResponseRecorder {
			publicDB.queries, privateDB.queries = nil, nil

			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, http.NoBody)
			if token != "" {
				r.Header.Set("Authorization", "Bearer "+token)
			}

			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)

			return w
		}

		table, _, _ := strings.Cut(strings.TrimPrefix(path, "/api/v1/"), "/")

		assert.Equal(t, expected[table], item.Get.Security != nil, path)

		if !expected[table] {
			for _, handler := range []http.Handler{handler, withoutPrivate} {
				w := call(handler, "")

				assert.Len(t, publicDB.queries, 1, path)
				assert.NotContains(t, strings.Join(publicDB.queries, ""), "private_example", path)
				assert.Empty(t, privateDB.queries, path)
				assert.Equal(t, []string{"public, max-age=60"}, w.Header().Values("Cache-Control"), path)
			}

			continue
		}

		served[table] = true

		w := call(handler, "")
		assert.Equal(t, http.StatusUnauthorized, w.Code, path)
		assert.Empty(t, publicDB.queries, path)
		assert.Empty(t, privateDB.queries, path)
		assert.Equal(t, []string{notStored}, w.Header().Values("Cache-Control"), path)

		w = call(handler, token)

		assert.Empty(t, publicDB.queries, path)
		require.Len(t, privateDB.queries, 1, "%s: %s", path, w.Body)
		assert.Contains(t, privateDB.queries[0], "private_example", path)
		assert.Equal(t, []string{notStored}, w.Header().Values("Cache-Control"), path)

		w = call(withoutPrivate, token)
		assert.Equal(t, http.StatusServiceUnavailable, w.Code, path)
		assert.Empty(t, publicDB.queries, path)
	}

	assert.Equal(t, expected, served, "every table in the private database has endpoints")
}

// noRows is a result without rows.
type noRows struct{ driver.Rows }

func (noRows) Next() bool   { return false }
func (noRows) Err() error   { return nil }
func (noRows) Close() error { return nil }

// answering is a database that answers every query with query.
type answering struct {
	database.DatabaseClient

	query func() (driver.Rows, error)
}

func (a *answering) Query(_ context.Context, _ string, _ ...any) (driver.Rows, error) {
	return a.query()
}

// TestPrivateResponsesAreNotStored checks the Cache-Control of each kind of response from a private table.
func TestPrivateResponsesAreNotStored(t *testing.T) {
	spec, err := handlers.GetSwagger()
	require.NoError(t, err)

	var path, filter string

	for candidate, item := range spec.Paths.Map() {
		if item.Get.Security != nil && !strings.Contains(candidate, "{") {
			path, filter = candidate, requiredFilter(item.Get)
		}
	}

	if path == "" {
		t.Skip("no private tables")
	}

	cfg, token := newTestServer(t)

	logger := logrus.New()
	logger.SetOutput(io.Discard)

	empty := func() (driver.Rows, error) { return noRows{}, nil }
	failing := func() (driver.Rows, error) { return nil, errRecorded }
	panicking := func() (driver.Rows, error) { panic("query") }

	tests := []struct {
		name, method, target, token string
		query                       func() (driver.Rows, error)
		want                        int
	}{
		{"rows", http.MethodGet, path + filter, token, empty, http.StatusOK},
		{"no token", http.MethodGet, path + filter, "", empty, http.StatusUnauthorized},
		{"bad token", http.MethodGet, path + filter, "bad", empty, http.StatusUnauthorized},
		{"unknown parameter", http.MethodGet, path + "?unknown=1", token, empty, http.StatusBadRequest},
		{"unknown path", http.MethodGet, path + "/a/b", token, empty, http.StatusNotFound},
		{"other method", http.MethodPost, path, token, empty, http.StatusMethodNotAllowed},
		{"failed query", http.MethodGet, path + filter, token, failing, http.StatusInternalServerError},
		{"panic", http.MethodGet, path + filter, token, panicking, http.StatusInternalServerError},
	}

	privateDB := &answering{}

	handler, err := newHandler(cfg, &recorder{}, privateDB, logger)
	require.NoError(t, err)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			privateDB.query = tt.query

			r := httptest.NewRequestWithContext(t.Context(), tt.method, tt.target, http.NoBody)
			if tt.token != "" {
				r.Header.Set("Authorization", "Bearer "+tt.token)
			}

			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)

			assert.Equal(t, tt.want, w.Code, w.Body)
			assert.Equal(t, []string{notStored}, w.Header().Values("Cache-Control"))
		})
	}
}
