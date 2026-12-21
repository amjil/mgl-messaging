package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"mgl-messaging/internal/model"
)

func TestAuthenticator_IntrospectCacheAndInvalidate(t *testing.T) {
	t.Parallel()

	userID := uuid.New()
	var calls atomic.Int32

	idServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth/introspect" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		u, p, ok := r.BasicAuth()
		if !ok || u != "messaging-svc" || p != "svc-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		calls.Add(1)
		_ = r.ParseForm()
		tok := r.FormValue("token")
		if tok != "valid-opaque-token" {
			_ = json.NewEncoder(w).Encode(map[string]any{"active": false})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"active":    true,
			"sub":       userID.String(),
			"client_id": "xamt-client-uuid",
			"exp":       time.Now().Add(10 * time.Minute).Unix(),
		})
	}))
	defer idServer.Close()

	a := NewAuthenticator(nil, AuthenticatorConfig{
		BaseURL:      idServer.URL,
		ClientID:     "messaging-svc",
		ClientSecret: "svc-secret",
		ClientAppMap: map[string]string{"xamt-client-uuid": "xamt"},
		CacheTTL:     30 * time.Second,
	})

	// 1. First call hits mgl-id; second call hits local cache.
	uid1, apps1, err := a.introspectToken(context.Background(), "valid-opaque-token")
	if err != nil {
		t.Fatalf("first introspect failed: %v", err)
	}
	if uid1 != userID || len(apps1) != 1 || apps1[0] != "xamt" {
		t.Fatalf("unexpected introspect result: uid=%s apps=%v", uid1, apps1)
	}

	uid2, _, err := a.introspectToken(context.Background(), "valid-opaque-token")
	if err != nil || uid2 != userID {
		t.Fatalf("cached introspect failed: uid=%s err=%v", uid2, err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected 1 upstream introspect call due to caching, got %d", got)
	}

	// 2. App resolution rejects mismatched X-App-Key and accepts matching or omitted hint.
	if app, err := a.resolveAppKey("xamt", apps1); err != nil || app != "xamt" {
		t.Fatalf("expected xamt resolved, got %q err=%v", app, err)
	}
	if app, err := a.resolveAppKey("", apps1); err != nil || app != "xamt" {
		t.Fatalf("expected single allowed app auto-selected, got %q err=%v", app, err)
	}
	if _, err := a.resolveAppKey("nomio", apps1); !errors.Is(err, ErrInvalidApp) {
		t.Fatalf("expected ErrInvalidApp for cross-app header, got %v", err)
	}

	// 3. Issue a WS ticket, then call InvalidateUser (simulating mgl.identity.user.disabled).
	ticket, _, err := a.IssueWSTicket(model.Principal{UserID: userID, AppKey: "xamt"})
	if err != nil {
		t.Fatalf("IssueWSTicket failed: %v", err)
	}

	a.InvalidateUser(userID)

	if _, err := a.ConsumeWSTicket(ticket); !errors.Is(err, ErrInvalidTicket) {
		t.Fatalf("expected invalidated WS ticket to be rejected, got %v", err)
	}

	// Next introspect must bypass cache and hit mgl-id again.
	if _, _, err := a.introspectToken(context.Background(), "valid-opaque-token"); err != nil {
		t.Fatalf("re-introspect after invalidate failed: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("expected 2 upstream introspect calls after InvalidateUser, got %d", got)
	}

	// 4. Inactive token is rejected and never cached.
	if _, _, err := a.introspectToken(context.Background(), "revoked-token"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("want ErrUnauthorized for inactive token, got %v", err)
	}
}

func TestAuthenticator_InFlightRevokeNotCached(t *testing.T) {
	t.Parallel()

	userID := uuid.New()
	inFlight := make(chan struct{})
	release := make(chan struct{})

	idServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(inFlight)
		<-release
		_ = json.NewEncoder(w).Encode(map[string]any{
			"active": true,
			"sub":    userID.String(),
			"exp":    time.Now().Add(5 * time.Minute).Unix(),
		})
	}))
	defer idServer.Close()

	a := NewAuthenticator(nil, AuthenticatorConfig{
		BaseURL:      idServer.URL,
		ClientID:     "messaging-svc",
		ClientSecret: "svc-secret",
		CacheTTL:     time.Minute,
	})

	errCh := make(chan error, 1)
	go func() {
		_, _, err := a.introspectToken(context.Background(), "race-token")
		errCh <- err
	}()

	<-inFlight
	a.InvalidateUser(userID)
	close(release)

	if err := <-errCh; !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized on in-flight revoke, got %v", err)
	}
}
