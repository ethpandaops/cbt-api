package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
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

// queriesPerRequest is how many queries ClickHouse plans in one request. Nearly all the time goes on round trips.
const queriesPerRequest = 25

var (
	errCollected  = errors.New("query was collected, not run")
	pathParameter = regexp.MustCompile(`\{[^}]+\}`)
)

// generatedQuery is the query that a request to an endpoint sends.
type generatedQuery struct {
	path, sql string
	args      []any
}

// collector is a database that only keeps the last query it gets.
type collector struct {
	database.DatabaseClient

	query *generatedQuery
}

func (c *collector) Query(_ context.Context, sql string, args ...any) (driver.Rows, error) {
	c.query = &generatedQuery{sql: sql, args: args}

	return nil, errCollected
}

// explain asks ClickHouse to plan the queries together, without running them. ignore(*) gives them one type for UNION ALL
// and uses every column: ClickHouse would drop the columns that count() doesn't need, along with their errors.
func explain(ctx context.Context, client database.DatabaseClient, queries ...generatedQuery) error {
	selects := make([]string, 0, len(queries))

	var args []any

	for _, query := range queries {
		selects = append(selects, "SELECT ignore(*) FROM ("+query.sql+")")
		args = append(args, query.args...)
	}

	rows, err := client.Query(ctx, "EXPLAIN "+strings.Join(selects, " UNION ALL "), args...)
	if err != nil {
		return err
	}

	return rows.Close()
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
	t.Parallel()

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

	t.Cleanup(func() { _ = client.Close() })

	db := &collector{}
	handler := handlers.Handler(&Server{db: db, config: cfg})

	spec, err := handlers.GetSwagger()
	require.NoError(t, err)

	var queries []generatedQuery

	for path, item := range spec.Paths.Map() {
		db.query = nil
		w := httptest.NewRecorder()

		handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, requestTo(path, item.Get), http.NoBody))

		if assert.NotNil(t, db.query, "%s sent no query: %s", path, w.Body) {
			db.query.path = path
			queries = append(queries, *db.query)
		}
	}

	for batch := range slices.Chunk(queries, queriesPerRequest) {
		if explain(t.Context(), client, batch...) == nil {
			continue
		}

		for _, query := range batch {
			assert.NoError(t, explain(t.Context(), client, query), query.path)
		}
	}
}
