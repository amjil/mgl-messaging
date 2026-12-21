package authorization

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"mgl-messaging/internal/model"
)

const (
	HeaderAppAuthz  = "X-App-Authz"
	DefaultAudience = "mgl-messaging"

	ActionDirectCreate  = "direct.create"
	ActionDirectSend    = "direct.send"
	ActionGroupCreate   = "group.create"
	ActionChannelCreate = "channel.create"
	ActionChannelRead   = "channel.read"
	ActionChannelSend   = "channel.send"
)

var ErrForbidden = errors.New("business authorization forbidden")

type tokenCtxKey struct{}

// Claims represents a short-lived signed authorization context issued by a business app (Xamt, Zangila, etc.).
type Claims struct {
	Actions        []string `json:"act"`
	ConversationID string   `json:"cid,omitempty"`
	TargetUserID   string   `json:"tid,omitempty"`
	jwt.RegisteredClaims
}

type CheckInput struct {
	Action         string
	ConversationID uuid.UUID
	TargetUserID   uuid.UUID
}

// Verifier validates app-signed authorization tokens against the current user and target resource.
type Verifier struct {
	secrets  map[string][]byte
	required bool
	maxTTL   time.Duration
	audience string
}

func NewVerifier(appSecrets map[string]string, required bool, maxTTL time.Duration) *Verifier {
	secrets := make(map[string][]byte, len(appSecrets))
	for appKey, secret := range appSecrets {
		k := strings.TrimSpace(appKey)
		s := strings.TrimSpace(secret)
		if k != "" && s != "" {
			secrets[k] = []byte(s)
		}
	}
	if maxTTL <= 0 {
		maxTTL = 15 * time.Minute
	}
	return &Verifier{
		secrets:  secrets,
		required: required,
		maxTTL:   maxTTL,
		audience: DefaultAudience,
	}
}

func WithToken(ctx context.Context, rawToken string) context.Context {
	trimmed := strings.TrimSpace(rawToken)
	if trimmed == "" {
		return ctx
	}
	return context.WithValue(ctx, tokenCtxKey{}, trimmed)
}

func TokenFromContext(ctx context.Context) string {
	v, _ := ctx.Value(tokenCtxKey{}).(string)
	return v
}

// ExtractTokenMiddleware copies the X-App-Authz HTTP header into request context.
func ExtractTokenMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if raw := strings.TrimSpace(r.Header.Get(HeaderAppAuthz)); raw != "" {
			r = r.WithContext(WithToken(r.Context(), raw))
		}
		next.ServeHTTP(w, r)
	})
}

// RequiresAuthz reports whether appKey enforces external X-App-Authz verification.
func (v *Verifier) RequiresAuthz(appKey string) bool {
	if v == nil {
		return false
	}
	if v.required {
		return true
	}
	_, ok := v.secrets[strings.TrimSpace(appKey)]
	return ok
}

func (v *Verifier) Verify(ctx context.Context, p model.Principal, in CheckInput) error {
	if v == nil {
		return nil
	}

	secret, hasSecret := v.secrets[p.AppKey]
	if !hasSecret {
		if v.required {
			return fmt.Errorf("%w: app %s has no authz secret configured", ErrForbidden, p.AppKey)
		}
		// Skip verification for unconfigured apps when AUTHZ_REQUIRED=false (local dev).
		return nil
	}

	rawToken := TokenFromContext(ctx)
	if rawToken == "" {
		return fmt.Errorf("%w: missing %s token for %s", ErrForbidden, HeaderAppAuthz, in.Action)
	}

	claims := &Claims{}
	token, err := jwt.ParseWithClaims(
		rawToken,
		claims,
		func(t *jwt.Token) (any, error) {
			return secret, nil
		},
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithAudience(v.audience),
		jwt.WithIssuer(p.AppKey),
		jwt.WithSubject(p.UserID.String()),
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(),
		jwt.WithLeeway(10*time.Second),
	)
	if err != nil || !token.Valid {
		return fmt.Errorf("%w: invalid or expired authz token", ErrForbidden)
	}

	// Enforce short-lived tokens so blocks and channel mutes take effect promptly.
	if claims.IssuedAt == nil || claims.ExpiresAt == nil {
		return fmt.Errorf("%w: authz token missing iat/exp", ErrForbidden)
	}
	if claims.ExpiresAt.Time.Sub(claims.IssuedAt.Time) > v.maxTTL+30*time.Second {
		return fmt.Errorf("%w: authz token ttl exceeds limit", ErrForbidden)
	}

	if !slices.Contains(claims.Actions, in.Action) {
		return fmt.Errorf("%w: action %s not permitted", ErrForbidden, in.Action)
	}

	if in.ConversationID != uuid.Nil && claims.ConversationID != in.ConversationID.String() {
		return fmt.Errorf("%w: conversation_id mismatch", ErrForbidden)
	}
	if in.TargetUserID != uuid.Nil && claims.TargetUserID != in.TargetUserID.String() {
		return fmt.Errorf("%w: target_user_id mismatch", ErrForbidden)
	}
	return nil
}

// SignToken is a reference helper that Xamt/Zangila Go backends can use to mint short-lived authz tokens.
func SignToken(secret, appKey string, userID uuid.UUID, actions []string, convID, targetUserID uuid.UUID, ttl time.Duration) (string, error) {
	now := time.Now().UTC()
	claims := Claims{
		Actions: actions,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    appKey,
			Subject:   userID.String(),
			Audience:  jwt.ClaimStrings{DefaultAudience},
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
		},
	}
	if convID != uuid.Nil {
		claims.ConversationID = convID.String()
	}
	if targetUserID != uuid.Nil {
		claims.TargetUserID = targetUserID.String()
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(secret))
}
