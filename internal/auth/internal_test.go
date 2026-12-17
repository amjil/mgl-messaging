package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
)

func TestInternalAuthenticator_Middleware(t *testing.T) {
	t.Parallel()

	xamtAppID := uuid.New()

	newAuth := func(tokens map[string]string, activeApps map[string]uuid.UUID) *InternalAuthenticator {
		return &InternalAuthenticator{
			tokens: tokens,
			verifyApp: func(_ context.Context, appKey string) (uuid.UUID, error) {
				if id, ok := activeApps[appKey]; ok {
					return id, nil
				}
				return uuid.Nil, ErrInvalidApp
			},
		}
	}

	okHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller, ok := InternalCallerFromContext(r.Context())
		if !ok || caller.AppKey != "xamt" || caller.AppID != xamtAppID {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	})

	t.Run("disabled when no tokens configured", func(t *testing.T) {
		t.Parallel()
		h := newAuth(nil, nil).Middleware(okHandler)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/internal/v1/conversations/channels", nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("want 503, got %d", rec.Code)
		}
	})

	t.Run("rejects wrong service token", func(t *testing.T) {
		t.Parallel()
		h := newAuth(map[string]string{"xamt": "secret-a"}, map[string]uuid.UUID{"xamt": xamtAppID}).Middleware(okHandler)
		req := httptest.NewRequest(http.MethodPost, "/internal/v1/conversations/channels", nil)
		req.Header.Set("X-Service-Name", "xamt")
		req.Header.Set("X-Service-Token", "wrong")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("want 401, got %d", rec.Code)
		}
	})

	t.Run("rejects inactive application", func(t *testing.T) {
		t.Parallel()
		h := newAuth(map[string]string{"xamt": "secret-a"}, map[string]uuid.UUID{}).Middleware(okHandler)
		req := httptest.NewRequest(http.MethodPost, "/internal/v1/conversations/channels", nil)
		req.Header.Set("X-Service-Name", "xamt")
		req.Header.Set("X-Service-Token", "secret-a")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("want 403, got %d", rec.Code)
		}
	})

	t.Run("allows valid service caller and attaches context", func(t *testing.T) {
		t.Parallel()
		h := newAuth(map[string]string{"xamt": "secret-a"}, map[string]uuid.UUID{"xamt": xamtAppID}).Middleware(okHandler)
		req := httptest.NewRequest(http.MethodPost, "/internal/v1/conversations/channels", nil)
		req.Header.Set("X-Service-Name", "XAMT")
		req.Header.Set("X-Service-Token", "secret-a")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("want 200, got %d", rec.Code)
		}
	})
}
