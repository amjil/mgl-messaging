package auth

import (
	"context"
	"crypto/subtle"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

type internalCtxKey struct{}

// InternalCaller represents an authenticated ecosystem backend (e.g. xamt, zangila).
type InternalCaller struct {
	AppID       uuid.UUID
	AppKey      string
	ServiceName string
}

type appVerifierFunc func(ctx context.Context, appKey string) (uuid.UUID, error)

type InternalAuthenticator struct {
	tokens    map[string]string
	verifyApp appVerifierFunc
}

func NewInternalAuthenticator(db *pgxpool.Pool, serviceTokens map[string]string) *InternalAuthenticator {
	copied := make(map[string]string, len(serviceTokens))
	for k, v := range serviceTokens {
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		if k != "" && v != "" {
			copied[k] = v
		}
	}
	return &InternalAuthenticator{
		tokens: copied,
		verifyApp: func(ctx context.Context, appKey string) (uuid.UUID, error) {
			var appID uuid.UUID
			err := db.QueryRow(ctx,
				`SELECT app_id FROM applications WHERE app_key = $1 AND status = 'active'`,
				appKey,
			).Scan(&appID)
			if err != nil {
				return uuid.Nil, ErrInvalidApp
			}
			return appID, nil
		},
	}
}

func (a *InternalAuthenticator) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a == nil || len(a.tokens) == 0 {
			http.Error(w, `{"error":"internal api disabled"}`, http.StatusServiceUnavailable)
			return
		}

		svcName := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Service-Name")))
		svcToken := strings.TrimSpace(r.Header.Get("X-Service-Token"))
		expected, ok := a.tokens[svcName]
		if !ok || svcToken == "" || subtle.ConstantTimeCompare([]byte(svcToken), []byte(expected)) != 1 {
			http.Error(w, `{"error":"invalid service credentials"}`, http.StatusUnauthorized)
			return
		}

		appID, err := a.verifyApp(r.Context(), svcName)
		if err != nil {
			http.Error(w, `{"error":"inactive or unknown application"}`, http.StatusForbidden)
			return
		}

		caller := InternalCaller{
			AppID:       appID,
			AppKey:      svcName,
			ServiceName: svcName,
		}
		ctx := context.WithValue(r.Context(), internalCtxKey{}, caller)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func InternalCallerFromContext(ctx context.Context) (InternalCaller, bool) {
	c, ok := ctx.Value(internalCtxKey{}).(InternalCaller)
	return c, ok
}
