package storageclient

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	grantIssuer   = "mgl-messaging"
	grantAudience = "mgl-storage"
)

var ErrGrantNotConfigured = errors.New("storage grant signer is not configured")

type GrantClaims struct {
	Issuer       string       `json:"iss"`
	Audience     string       `json:"aud"`
	ResourceType ResourceType `json:"res_type"`
	ObjectID     uuid.UUID    `json:"obj_id"`
	ViewerID     uuid.UUID    `json:"sub"`
	ExpiresAt    int64        `json:"exp"`
}

type GrantSigner struct {
	secret    []byte
	publicURL string
	ttl       time.Duration
}

func NewGrantSigner(secret, publicURL string, ttl time.Duration) *GrantSigner {
	if ttl <= 0 {
		ttl = 120 * time.Second
	}
	return &GrantSigner{
		secret:    []byte(strings.TrimSpace(secret)),
		publicURL: strings.TrimRight(strings.TrimSpace(publicURL), "/"),
		ttl:       ttl,
	}
}

func (g *GrantSigner) Enabled() bool {
	return g != nil && len(g.secret) > 0 && g.publicURL != ""
}

// Sign creates a short-lived HMAC-SHA256 capability token for a single mgl-storage object.
func (g *GrantSigner) Sign(resType ResourceType, objectID, viewerID uuid.UUID) (string, time.Time, error) {
	if !g.Enabled() {
		return "", time.Time{}, ErrGrantNotConfigured
	}

	exp := time.Now().UTC().Add(g.ttl)
	raw, err := json.Marshal(GrantClaims{
		Issuer:       grantIssuer,
		Audience:     grantAudience,
		ResourceType: resType,
		ObjectID:     objectID,
		ViewerID:     viewerID,
		ExpiresAt:    exp.Unix(),
	})
	if err != nil {
		return "", time.Time{}, err
	}

	payloadB64 := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, g.secret)
	_, _ = mac.Write([]byte(payloadB64))
	sigB64 := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))

	return payloadB64 + "." + sigB64, exp, nil
}

// BuildURL constructs a direct download/preview URL pointing to mgl-storage with the grant query parameter.
func (g *GrantSigner) BuildURL(resType ResourceType, objectID uuid.UUID, variant, token string) (string, error) {
	if !g.Enabled() {
		return "", ErrGrantNotConfigured
	}
	q := url.Values{}
	q.Set("grant", token)

	switch resType {
	case ResourceFile:
		return fmt.Sprintf("%s/api/v1/files/%s?%s", g.publicURL, objectID.String(), q.Encode()), nil
	case ResourceImage:
		if variant == "" {
			variant = "medium"
		}
		if variant != "medium" && variant != "thumbnail" {
			return "", fmt.Errorf("invalid image variant %q", variant)
		}
		return fmt.Sprintf("%s/api/v1/images/%s/%s?%s", g.publicURL, objectID.String(), variant, q.Encode()), nil
	default:
		return "", fmt.Errorf("unsupported resource type %q", resType)
	}
}
