package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/getkin/kin-openapi/openapi3"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ethpandaops/cbt-api/internal/config"
	"github.com/ethpandaops/cbt-api/internal/database"
	"github.com/ethpandaops/cbt-api/internal/handlers"
)

var (
	errExplained  = errors.New("query was explained, not run")
	pathParameter = regexp.MustCompile(`\{[^}]+\}`)
)

// explainer asks ClickHouse to plan each query without running it, and keeps the last result.
type explainer struct {
	database.DatabaseClient

	explained bool
	err       error
}

func (e *explainer) Query(ctx context.Context, query string, args ...any) (driver.Rows, error) {
	e.explained = true

	rows, err := e.DatabaseClient.Query(ctx, "EXPLAIN "+query, args...)
	if err == nil {
		err = rows.Close()
	}

	e.err = err

	return nil, errExplained
}

// requestTo returns a request path that satisfies the operation's required filters.
func requestTo(path string, operation *openapi3.Operation) string {
	target := pathParameter.ReplaceAllString(path, "1")

	for _, parameter := range operation.Parameters {
		if strings.HasSuffix(parameter.Value.Name, "_eq") && parameter.Value.Extensions["x-required-group"] != nil {
			return target + "?" + parameter.Value.Name + "=1"
		}
	}

	return target
}

// TestGeneratedQueries checks that ClickHouse accepts the SQL of every endpoint. It needs the ClickHouse that the code
// was generated from: set CONFIG_FILE, or run make test-queries.
func TestGeneratedQueries(t *testing.T) {
	configFile := os.Getenv("CONFIG_FILE")
	if configFile == "" {
		t.Skip("CONFIG_FILE is not set")
	}

	cfg, err := config.Load(configFile)
	require.NoError(t, err)

	logger := logrus.New()
	logger.SetOutput(io.Discard)

	client, err := database.NewClient(&cfg.ClickHouse, logger)
	require.NoError(t, err)

	defer client.Close()

	db := &explainer{DatabaseClient: client}
	handler := handlers.Handler(&Server{db: db, config: cfg})

	spec, err := handlers.GetSwagger()
	require.NoError(t, err)

	for path, item := range spec.Paths.Map() {
		db.explained, db.err = false, nil
		w := httptest.NewRecorder()

		handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, requestTo(path, item.Get), http.NoBody))

		assert.True(t, db.explained, "%s sent no query: %s", path, w.Body)
		assert.NoError(t, db.err, path)
	}
}
