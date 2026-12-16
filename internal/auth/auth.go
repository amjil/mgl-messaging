package auth

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"mgl-messaging/internal/model"
)

type ctxKey struct{}

var (
	ErrUnauthorized  = errors.New("unauthorized")
	ErrInvalidApp    = errors.New("invalid or inactive application")
	ErrInvalidTicket = errors.New("invalid or expired websocket ticket")
)

type Authenticator struct {
	db        *pgxpool.Pool
	jwtSecret []byte
	devMode   bool

	mu      sync.Mutex
	tickets map[string]wsTicket
}

type wsTicket struct {
	Principal model.Principal
	ExpiresAt time.Time
}

func NewAuthenticator(db *pgxpool.Pool, jwtSecret string, devMode bool) *Authenticator {
	return &Authenticator{
		db:        db,
		jwtSecret: []byte(jwtSecret),
		devMode:   devMode,
		tickets:   make(map[string]wsTicket),
	}
}

func (a *Authenticator) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		appKey := strings.TrimSpace(r.Header.Get("X-App-Key"))
		if appKey == "" {
			writeUnauthorizedJSON(w, "missing X-App-Key header")
			return
		}

		appID, err := a.verifyApp(r.Context(), appKey)
		if err != nil {
			writeUnauthorizedJSON(w, "invalid application")
			return
		}

		userID, err := a.verifyBearer(r.Header.Get("Authorization"))
		if err != nil {
			writeUnauthorizedJSON(w, "invalid user token")
			return
		}

		principal := model.Principal{
			UserID: userID,
			AppID:  appID,
			AppKey: appKey,
		}
		ctx := context.WithValue(r.Context(), ctxKey{}, principal)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func writeUnauthorizedJSON(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write([]byte(`{"error":"` + msg + `"}`))
}

func PrincipalFromContext(ctx context.Context) (model.Principal, bool) {
	p, ok := ctx.Value(ctxKey{}).(model.Principal)
	return p, ok
}

func (a *Authenticator) verifyApp(ctx context.Context, appKey string) (uuid.UUID, error) {
	var appID uuid.UUID
	err := a.db.QueryRow(ctx,
		`SELECT app_id FROM applications WHERE app_key = $1 AND status = 'active'`,
		appKey,
	).Scan(&appID)
	if err != nil {
		return uuid.Nil, ErrInvalidApp
	}
	return appID, nil
}

func (a *Authenticator) verifyBearer(header string) (uuid.UUID, error) {
	parts := strings.SplitN(header, " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return uuid.Nil, ErrUnauthorized
	}
	rawToken := strings.TrimSpace(parts[1])

	// Allow simple dev token format: "Bearer dev:<user_uuid>" when devMode is enabled.
	if a.devMode && strings.HasPrefix(rawToken, "dev:") {
		uid, err := uuid.Parse(strings.TrimPrefix(rawToken, "dev:"))
		if err != nil {
			return uuid.Nil, ErrUnauthorized
		}
		return uid, nil
	}

	token, err := jwt.Parse(rawToken, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, ErrUnauthorized
		}
		return a.jwtSecret, nil
	})
	if err != nil || !token.Valid {
		return uuid.Nil, ErrUnauthorized
	}

	claims, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		return uuid.Nil, ErrUnauthorized
	}
	sub, _ := claims["sub"].(string)
	uid, err := uuid.Parse(sub)
	if err != nil {
		return uuid.Nil, ErrUnauthorized
	}
	return uid, nil
}

// IssueWSTicket creates a short-lived, single-use ticket for WebSocket upgrade.
func (a *Authenticator) IssueWSTicket(p model.Principal) (string, time.Time, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", time.Time{}, err
	}
	code := hex.EncodeToString(buf)
	exp := time.Now().UTC().Add(30 * time.Second)

	a.mu.Lock()
	defer a.mu.Unlock()
	// Lazy cleanup of expired tickets.
	now := time.Now().UTC()
	for k, v := range a.tickets {
		if now.After(v.ExpiresAt) {
			delete(a.tickets, k)
		}
	}
	a.tickets[code] = wsTicket{Principal: p, ExpiresAt: exp}
	return code, exp, nil
}

// ConsumeWSTicket validates and deletes a one-time WebSocket ticket.
func (a *Authenticator) ConsumeWSTicket(code string) (model.Principal, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	t, ok := a.tickets[code]
	if !ok {
		return model.Principal{}, ErrInvalidTicket
	}
	delete(a.tickets, code)
	if time.Now().UTC().After(t.ExpiresAt) {
		return model.Principal{}, ErrInvalidTicket
	}
	return t.Principal, nil
}
