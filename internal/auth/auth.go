package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"mgl-messaging/internal/model"
)

type ctxKey struct{}

var (
	ErrUnauthorized  = errors.New("unauthorized")
	ErrInvalidApp    = errors.New("invalid or inactive application")
	ErrInvalidTicket = errors.New("invalid or expired websocket ticket")
	ErrAuthService   = errors.New("identity service unavailable")
)

const (
	maxIntrospectCacheEntries = 10000
	maxIntrospectBodyBytes    = 64 << 10
	maxRevokedEntries         = 10000
)

type AuthenticatorConfig struct {
	BaseURL      string
	ClientID     string
	ClientSecret string
	ClientAppMap map[string]string
	CacheTTL     time.Duration
	Timeout      time.Duration
	DevMode      bool
}

type Authenticator struct {
	db           *pgxpool.Pool
	httpClient   *http.Client
	baseURL      string
	clientID     string
	clientSecret string
	clientAppMap map[string]string
	cacheTTL     time.Duration
	devMode      bool

	mu        sync.Mutex
	tickets   map[string]wsTicket
	cache     map[string]cachedPrincipal
	revokedAt map[uuid.UUID]time.Time
}

type wsTicket struct {
	Principal model.Principal
	ExpiresAt time.Time
}

type cachedPrincipal struct {
	UserID      uuid.UUID
	AllowedApps []string
	ExpiresAt   time.Time
}

type introspectPayload struct {
	Active   bool     `json:"active"`
	Sub      string   `json:"sub"`
	ClientID string   `json:"client_id"`
	Scope    string   `json:"scope"`
	Exp      int64    `json:"exp"`
	Apps     []string `json:"apps"`
	App      string   `json:"app"`
}

func NewAuthenticator(db *pgxpool.Pool, cfg AuthenticatorConfig) *Authenticator {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	cacheTTL := cfg.CacheTTL
	if cacheTTL <= 0 {
		cacheTTL = 30 * time.Second
	}
	appMap := make(map[string]string, len(cfg.ClientAppMap))
	for k, v := range cfg.ClientAppMap {
		k = strings.TrimSpace(k)
		v = strings.ToLower(strings.TrimSpace(v))
		if k != "" && v != "" {
			appMap[k] = v
		}
	}
	return &Authenticator{
		db: db,
		httpClient: &http.Client{
			Timeout: timeout,
		},
		baseURL:      strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"),
		clientID:     cfg.ClientID,
		clientSecret: cfg.ClientSecret,
		clientAppMap: appMap,
		cacheTTL:     cacheTTL,
		devMode:      cfg.DevMode,
		tickets:      make(map[string]wsTicket),
		cache:        make(map[string]cachedPrincipal),
		revokedAt:    make(map[uuid.UUID]time.Time),
	}
}

func (a *Authenticator) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawToken, err := extractBearerToken(r.Header.Get("Authorization"))
		if err != nil {
			http.Error(w, `{"error":"invalid user token"}`, http.StatusUnauthorized)
			return
		}

		userID, allowedApps, err := a.introspectToken(r.Context(), rawToken)
		if err != nil {
			if errors.Is(err, ErrAuthService) {
				http.Error(w, `{"error":"identity service unavailable"}`, http.StatusServiceUnavailable)
				return
			}
			http.Error(w, `{"error":"invalid user token"}`, http.StatusUnauthorized)
			return
		}

		requestedApp := strings.ToLower(strings.TrimSpace(r.Header.Get("X-App-Key")))
		appKey, err := a.resolveAppKey(requestedApp, allowedApps)
		if err != nil {
			http.Error(w, `{"error":"invalid application"}`, http.StatusUnauthorized)
			return
		}

		appID, err := a.verifyApp(r.Context(), appKey)
		if err != nil {
			http.Error(w, `{"error":"invalid application"}`, http.StatusUnauthorized)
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

func PrincipalFromContext(ctx context.Context) (model.Principal, bool) {
	p, ok := ctx.Value(ctxKey{}).(model.Principal)
	return p, ok
}

func extractBearerToken(header string) (string, error) {
	parts := strings.SplitN(strings.TrimSpace(header), " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return "", ErrUnauthorized
	}
	tok := strings.TrimSpace(parts[1])
	if tok == "" {
		return "", ErrUnauthorized
	}
	return tok, nil
}

func (a *Authenticator) resolveAppKey(requestedApp string, allowedApps []string) (string, error) {
	if requestedApp != "" {
		if len(allowedApps) == 0 {
			return requestedApp, nil
		}
		for _, allowed := range allowedApps {
			if strings.EqualFold(allowed, requestedApp) {
				return requestedApp, nil
			}
		}
		return "", ErrInvalidApp
	}
	if len(allowedApps) == 1 {
		return strings.ToLower(strings.TrimSpace(allowedApps[0])), nil
	}
	return "", ErrInvalidApp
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

func (a *Authenticator) introspectToken(ctx context.Context, rawToken string) (uuid.UUID, []string, error) {
	if a.devMode && strings.HasPrefix(rawToken, "dev:") {
		uid, err := uuid.Parse(strings.TrimPrefix(rawToken, "dev:"))
		if err != nil {
			return uuid.Nil, nil, ErrUnauthorized
		}
		return uid, nil, nil
	}

	tokenKey := hashToken(rawToken)
	startedAt := time.Now().UTC()

	a.mu.Lock()
	if entry, ok := a.cache[tokenKey]; ok {
		if startedAt.Before(entry.ExpiresAt) {
			apps := append([]string(nil), entry.AllowedApps...)
			a.mu.Unlock()
			return entry.UserID, apps, nil
		}
		delete(a.cache, tokenKey)
	}
	a.mu.Unlock()

	if a.baseURL == "" {
		return uuid.Nil, nil, fmt.Errorf("%w: missing AmjilIDBaseURL", ErrAuthService)
	}

	form := url.Values{}
	form.Set("token", rawToken)

	endpoint := a.baseURL + "/oauth/introspect"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return uuid.Nil, nil, fmt.Errorf("%w: build request: %w", ErrAuthService, err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if a.clientID != "" {
		req.SetBasicAuth(a.clientID, a.clientSecret)
	}

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return uuid.Nil, nil, fmt.Errorf("%w: %w", ErrAuthService, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		return uuid.Nil, nil, ErrUnauthorized
	}
	if resp.StatusCode != http.StatusOK {
		return uuid.Nil, nil, fmt.Errorf("%w: status %d", ErrAuthService, resp.StatusCode)
	}

	var payload introspectPayload
	limited := io.LimitReader(resp.Body, maxIntrospectBodyBytes)
	if err := json.NewDecoder(limited).Decode(&payload); err != nil {
		return uuid.Nil, nil, fmt.Errorf("%w: decode response: %w", ErrAuthService, err)
	}
	now := time.Now().UTC()
	if !payload.Active || strings.TrimSpace(payload.Sub) == "" {
		return uuid.Nil, nil, ErrUnauthorized
	}
	if payload.Exp > 0 && now.Unix() >= payload.Exp {
		return uuid.Nil, nil, ErrUnauthorized
	}

	userID, err := uuid.Parse(strings.TrimSpace(payload.Sub))
	if err != nil {
		return uuid.Nil, nil, ErrUnauthorized
	}

	allowedApps := a.extractAllowedApps(payload)

	exp := now.Add(a.cacheTTL)
	if payload.Exp > 0 {
		tokenExp := time.Unix(payload.Exp, 0).UTC()
		if tokenExp.Before(exp) {
			exp = tokenExp
		}
	}

	a.mu.Lock()
	if revAt, ok := a.revokedAt[userID]; ok && !revAt.Before(startedAt) {
		a.mu.Unlock()
		return uuid.Nil, nil, ErrUnauthorized
	}
	if exp.After(now) {
		if len(a.cache) >= maxIntrospectCacheEntries {
			for k, entry := range a.cache {
				if !now.Before(entry.ExpiresAt) {
					delete(a.cache, k)
				}
			}
			if len(a.cache) >= maxIntrospectCacheEntries {
				clear(a.cache)
			}
		}
		a.cache[tokenKey] = cachedPrincipal{
			UserID:      userID,
			AllowedApps: append([]string(nil), allowedApps...),
			ExpiresAt:   exp,
		}
	}
	a.mu.Unlock()

	return userID, allowedApps, nil
}

func (a *Authenticator) extractAllowedApps(payload introspectPayload) []string {
	seen := make(map[string]struct{}, len(payload.Apps)+2)
	out := make([]string, 0, len(payload.Apps)+2)
	add := func(s string) {
		s = strings.ToLower(strings.TrimSpace(s))
		if s == "" {
			return
		}
		if _, exists := seen[s]; !exists {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	for _, app := range payload.Apps {
		add(app)
	}
	add(payload.App)
	if mapped, ok := a.clientAppMap[strings.TrimSpace(payload.ClientID)]; ok {
		add(mapped)
	}
	return out
}

func hashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// InvalidateUser purges all cached introspection entries and pending WS tickets for userID.
func (a *Authenticator) InvalidateUser(userID uuid.UUID) {
	if userID == uuid.Nil {
		return
	}
	now := time.Now().UTC()

	a.mu.Lock()
	defer a.mu.Unlock()

	if len(a.revokedAt) >= maxRevokedEntries {
		cutoff := now.Add(-2 * a.cacheTTL)
		for uid, ts := range a.revokedAt {
			if ts.Before(cutoff) {
				delete(a.revokedAt, uid)
			}
		}
	}
	a.revokedAt[userID] = now

	for k, v := range a.cache {
		if v.UserID == userID {
			delete(a.cache, k)
		}
	}
	for k, t := range a.tickets {
		if t.Principal.UserID == userID {
			delete(a.tickets, k)
		}
	}
}

// IssueWSTicket creates a short-lived, single-use ticket bound to an authenticated Principal.
func (a *Authenticator) IssueWSTicket(p model.Principal) (string, time.Time, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", time.Time{}, err
	}
	code := hex.EncodeToString(buf)
	now := time.Now().UTC()
	exp := now.Add(30 * time.Second)

	a.mu.Lock()
	defer a.mu.Unlock()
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
