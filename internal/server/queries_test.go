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

type resultKey struct{}

// result is what ClickHouse said about the query of one request.
type result struct {
	explained bool
	err       error
}

// explainer asks ClickHouse to plan each query without running it, and puts the answer in the request's result.
type explainer struct {
	database.DatabaseClient
}

func (e explainer) Query(ctx context.Context, query string, args ...any) (driver.Rows, error) {
	rows, err := e.DatabaseClient.Query(ctx, "EXPLAIN "+query, args...)
	if err == nil {
		err = rows.Close()
	}

	if answer, ok := ctx.Value(resultKey{}).(*result); ok {
		answer.explained, answer.err = true, err
	}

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

	handler := handlers.Handler(&Server{db: explainer{client}, config: cfg})

	spec, err := handlers.GetSwagger()
	require.NoError(t, err)

	for path, item := range spec.Paths.Map() {
		t.Run(path, func(t *testing.T) {
			t.Parallel()

			answer := &result{}
			ctx := context.WithValue(t.Context(), resultKey{}, answer)
			w := httptest.NewRecorder()

			handler.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, requestTo(path, item.Get), http.NoBody))

			assert.True(t, answer.explained, "no query was sent: %s", w.Body)
			assert.NoError(t, answer.err)
		})
	}
}
