package storageclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
)

type ResourceType string

const (
	ResourceFile  ResourceType = "file"
	ResourceImage ResourceType = "image"
)

var (
	ErrStorageUnavailable = errors.New("storage service unavailable")
	ErrInvalidAttachment  = errors.New("invalid or unauthorized attachment")
)

type VerifyItem struct {
	ResourceType ResourceType `json:"resource_type"`
	ObjectID     uuid.UUID    `json:"object_id"`
}

type VerifiedMeta struct {
	ResourceType ResourceType
	ObjectID     uuid.UUID
	Metadata     map[string]any
}

type Client interface {
	VerifyOwnership(ctx context.Context, ownerID uuid.UUID, appKey string, items []VerifyItem) (map[uuid.UUID]VerifiedMeta, error)
}

// MapAttachmentType maps messaging attachment_type values to mgl-storage resource types.
func MapAttachmentType(attachmentType string) (ResourceType, error) {
	switch strings.ToLower(strings.TrimSpace(attachmentType)) {
	case "image":
		return ResourceImage, nil
	case "file", "audio", "video", "document":
		return ResourceFile, nil
	default:
		return "", fmt.Errorf("%w: unsupported attachment_type %q", ErrInvalidAttachment, attachmentType)
	}
}

type HTTPClientConfig struct {
	BaseURL      string
	ServiceName  string
	ServiceToken string
	Timeout      time.Duration
}

type HTTPClient struct {
	baseURL      string
	serviceName  string
	serviceToken string
	httpClient   *http.Client
}

func NewHTTPClient(cfg HTTPClientConfig) *HTTPClient {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	return &HTTPClient{
		baseURL:      strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"),
		serviceName:  strings.TrimSpace(cfg.ServiceName),
		serviceToken: strings.TrimSpace(cfg.ServiceToken),
		httpClient:   &http.Client{Timeout: timeout},
	}
}

func (c *HTTPClient) VerifyOwnership(
	ctx context.Context,
	ownerID uuid.UUID,
	appKey string,
	items []VerifyItem,
) (map[uuid.UUID]VerifiedMeta, error) {
	if len(items) == 0 {
		return map[uuid.UUID]VerifiedMeta{}, nil
	}
	if c.baseURL == "" {
		return nil, ErrStorageUnavailable
	}

	reqBody, err := json.Marshal(map[string]any{
		"owner_id": ownerID,
		"app_name": appKey,
		"items":    items,
	})
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/internal/v1/objects/verify", bytes.NewReader(reqBody))
	if err != nil {
		return nil, fmt.Errorf("%w: build verify request: %w", ErrStorageUnavailable, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Service-Name", c.serviceName)
	req.Header.Set("X-Service-Token", c.serviceToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStorageUnavailable, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusBadRequest {
		return nil, ErrInvalidAttachment
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: unexpected status %d", ErrStorageUnavailable, resp.StatusCode)
	}

	var parsed struct {
		Items []struct {
			ResourceType string         `json:"resource_type"`
			ObjectID     uuid.UUID      `json:"object_id"`
			Valid        bool           `json:"valid"`
			Reason       string         `json:"reason"`
			Metadata     map[string]any `json:"metadata"`
		} `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return nil, fmt.Errorf("%w: decode verify response: %w", ErrStorageUnavailable, err)
	}

	verified := make(map[uuid.UUID]VerifiedMeta, len(parsed.Items))
	for _, it := range parsed.Items {
		if !it.Valid {
			if it.Reason == "internal_error" {
				return nil, ErrStorageUnavailable
			}
			return nil, fmt.Errorf("%w: object %s (%s)", ErrInvalidAttachment, it.ObjectID, it.Reason)
		}
		verified[it.ObjectID] = VerifiedMeta{
			ResourceType: ResourceType(it.ResourceType),
			ObjectID:     it.ObjectID,
			Metadata:     it.Metadata,
		}
	}

	for _, reqItem := range items {
		if _, ok := verified[reqItem.ObjectID]; !ok {
			return nil, fmt.Errorf("%w: missing verification result for %s", ErrInvalidAttachment, reqItem.ObjectID)
		}
	}

	return verified, nil
}
