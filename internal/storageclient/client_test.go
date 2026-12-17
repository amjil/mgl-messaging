package storageclient

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestHTTPClient_VerifyOwnership(t *testing.T) {
	t.Parallel()

	ownerID := uuid.New()
	fileID := uuid.New()
	imgID := uuid.New()

	t.Run("success merges authoritative metadata", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/internal/v1/objects/verify" {
				t.Errorf("unexpected path: %s", r.URL.Path)
			}
			if r.Header.Get("X-Service-Name") != "mgl-messaging" || r.Header.Get("X-Service-Token") != "tok-1" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{
						"resource_type": "file",
						"object_id":     fileID,
						"valid":         true,
						"metadata":      map[string]any{"mime_type": "application/pdf", "file_size": 1024},
					},
					{
						"resource_type": "image",
						"object_id":     imgID,
						"valid":         true,
						"metadata":      map[string]any{"width": 800, "height": 600},
					},
				},
			})
		}))
		defer srv.Close()

		cli := NewHTTPClient(HTTPClientConfig{
			BaseURL:      srv.URL,
			ServiceName:  "mgl-messaging",
			ServiceToken: "tok-1",
		})

		got, err := cli.VerifyOwnership(context.Background(), ownerID, "xamt", []VerifyItem{
			{ResourceType: ResourceFile, ObjectID: fileID},
			{ResourceType: ResourceImage, ObjectID: imgID},
		})
		if err != nil {
			t.Fatalf("VerifyOwnership failed: %v", err)
		}
		if got[fileID].Metadata["mime_type"] != "application/pdf" || got[imgID].Metadata["width"] != float64(800) {
			t.Fatalf("unexpected verified metadata: %+v", got)
		}
	})

	t.Run("any invalid item fails whole request with ErrInvalidAttachment", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"resource_type": "file", "object_id": fileID, "valid": true},
					{"resource_type": "image", "object_id": imgID, "valid": false, "reason": "forbidden_owner"},
				},
			})
		}))
		defer srv.Close()

		cli := NewHTTPClient(HTTPClientConfig{BaseURL: srv.URL, ServiceName: "mgl-messaging", ServiceToken: "tok"})
		_, err := cli.VerifyOwnership(context.Background(), ownerID, "xamt", []VerifyItem{
			{ResourceType: ResourceFile, ObjectID: fileID},
			{ResourceType: ResourceImage, ObjectID: imgID},
		})
		if !errors.Is(err, ErrInvalidAttachment) {
			t.Fatalf("want ErrInvalidAttachment, got %v", err)
		}
	})

	t.Run("503 maps to ErrStorageUnavailable", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv.Close()

		cli := NewHTTPClient(HTTPClientConfig{BaseURL: srv.URL, ServiceName: "mgl-messaging", ServiceToken: "tok"})
		_, err := cli.VerifyOwnership(context.Background(), ownerID, "xamt", []VerifyItem{
			{ResourceType: ResourceFile, ObjectID: fileID},
		})
		if !errors.Is(err, ErrStorageUnavailable) {
			t.Fatalf("want ErrStorageUnavailable, got %v", err)
		}
	})
}

func TestGrantSigner_SignAndBuildURL(t *testing.T) {
	t.Parallel()

	signer := NewGrantSigner("shared-grant-secret-32-bytes-long", "https://storage.amjil.net/", 120*time.Second)
	objID := uuid.New()
	viewerID := uuid.New()

	tok, exp, err := signer.Sign(ResourceImage, objID, viewerID)
	if err != nil {
		t.Fatalf("Sign failed: %v", err)
	}
	if time.Until(exp) < 110*time.Second || time.Until(exp) > 125*time.Second {
		t.Fatalf("unexpected expiration window: %v", time.Until(exp))
	}

	payloadB64, sigB64, ok := strings.Cut(tok, ".")
	if !ok || payloadB64 == "" || sigB64 == "" {
		t.Fatalf("unexpected token format: %q", tok)
	}
	raw, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	var claims GrantClaims
	if err := json.Unmarshal(raw, &claims); err != nil {
		t.Fatalf("unmarshal claims: %v", err)
	}
	if claims.Issuer != "mgl-messaging" || claims.Audience != "mgl-storage" || claims.ObjectID != objID || claims.ViewerID != viewerID {
		t.Fatalf("unexpected claims: %+v", claims)
	}

	signedURL, err := signer.BuildURL(ResourceImage, objID, "thumbnail", tok)
	if err != nil {
		t.Fatalf("BuildURL failed: %v", err)
	}
	parsed, err := url.Parse(signedURL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	wantPath := "/api/v1/images/" + objID.String() + "/thumbnail"
	if parsed.Path != wantPath || parsed.Query().Get("grant") != tok {
		t.Fatalf("unexpected signed url: %s", signedURL)
	}

	if _, err := signer.BuildURL(ResourceImage, objID, "original", tok); err == nil {
		t.Fatal("expected error for unsupported variant 'original'")
	}
}
