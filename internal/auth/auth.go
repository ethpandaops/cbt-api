// Package auth requires an OIDC token for the endpoints of private tables.
package auth

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/coreos/go-oidc/v3/oidc"

	"github.com/ethpandaops/cbt-api/internal/config"
	"github.com/ethpandaops/cbt-api/internal/database"
	apierrors "github.com/ethpandaops/cbt-api/internal/errors"
)

var (
	errNotAuthenticated = errors.New("private table queried without a verified token")
	errNotServed        = errors.New("private tables are not served here")
	errOtherClient      = errors.New("token was issued to another client")
)

// keysTimeout bounds a fetch of the issuer's keys, which every request that needs them waits for.
const keysTimeout = 10 * time.Second

type subjectKey struct{}

// Middleware lets a request to a path under prefix through only with a valid token of an allowed group.
// Without a complete config it lets none through. The issuer's keys are fetched when a token needs them, so other
// paths work whether or not the issuer is reachable.
func Middleware(cfg config.AuthConfig, prefix string) func(http.Handler) http.Handler {
	var verifier *oidc.IDTokenVerifier

	if cfg.Issuer != "" && cfg.JWKSURL != "" && cfg.ClientID != "" && len(cfg.Groups) > 0 {
		client := &http.Client{Timeout: keysTimeout}
		keys := oidc.NewRemoteKeySet(oidc.ClientContext(context.Background(), client), cfg.JWKSURL)
		verifier = oidc.NewVerifier(cfg.Issuer, keys, &oidc.Config{
			ClientID:             cfg.ClientID,
			SupportedSigningAlgs: []string{oidc.RS256, oidc.ES256},
		})
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasPrefix(r.URL.Path, prefix) {
				next.ServeHTTP(w, r)

				return
			}

			w.Header().Set("Cache-Control", "private, no-store")

			if verifier == nil {
				apierrors.Unavailable("private tables are not served here").WriteJSON(w)

				return
			}

			subject, status := authenticate(r, verifier, cfg)
			if status != nil {
				w.Header().Set("WWW-Authenticate", "Bearer")
				status.WriteJSON(w)

				return
			}

			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), subjectKey{}, subject)))
		})
	}
}

// authenticate returns the subject of the request's token, or the error to answer with.
func authenticate(r *http.Request, verifier *oidc.IDTokenVerifier, cfg config.AuthConfig) (string, *apierrors.Status) {
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return "", apierrors.Unauthenticated("this table needs a bearer token")
	}

	token, err := verifier.Verify(r.Context(), raw)
	if err != nil {
		return "", apierrors.Unauthenticated("invalid token")
	}

	var claims struct {
		AuthorizedParty *string  `json:"azp"`
		Groups          []string `json:"groups"`
	}

	err = token.Claims(&claims)
	if err == nil && claims.AuthorizedParty != nil && *claims.AuthorizedParty != cfg.ClientID {
		err = errOtherClient
	}

	if err != nil {
		return "", apierrors.Unauthenticated("invalid token")
	}

	allowed := func(group string) bool { return slices.Contains(cfg.Groups, group) }
	if !slices.ContainsFunc(claims.Groups, allowed) {
		return "", apierrors.PermissionDenied("your account has no access to this table")
	}

	return token.Subject, nil
}

// Client reads private tables.
type Client struct {
	db database.DatabaseClient
}

// NewClient wraps the connection to the private tables, so that a query runs only for a request that Middleware let
// through: an endpoint that Middleware misses still reads nothing. db is nil where no private tables are served.
func NewClient(db database.DatabaseClient) *Client {
	return &Client{db: db}
}

// Query runs a query for an authenticated request.
func (c *Client) Query(ctx context.Context, query string, args ...any) (driver.Rows, error) {
	if ctx.Value(subjectKey{}) == nil {
		return nil, errNotAuthenticated
	}

	if c.db == nil {
		return nil, errNotServed
	}

	return c.db.Query(ctx, query, args...)
}
