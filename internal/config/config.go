package config

import (
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Addr                  string
	DatabaseURL           string
	JWTSecret             string // retained for env compatibility; auth uses introspection
	DevAuthEnabled        bool
	AmjilIDBaseURL        string
	AmjilIDClientID       string
	AmjilIDClientSecret   string
	AmjilIDClientAppMap   map[string]string
	AuthCacheTTL          time.Duration
	AllowedOrigins        []string
	EventBusEnabled       bool
	EventBusEndpoint      string
	EventBusUser          string
	EventBusPassword      string
	EventBusToken         string
	EventBusTLSCA         string
	WSHeartbeat           time.Duration
	WSTimeout             time.Duration
	WSMaxMsgSize          int64
	MaxSendQueue          int
	MaxConnsPerUser       int
	HTTPMaxBodyBytes      int64
	MaxGroupMembers       int
	RecallWindow          time.Duration
	AuthzSecrets          map[string]string
	AuthzRequired         bool
	AuthzMaxTTL           time.Duration
	StorageInternalURL    string
	StoragePublicURL      string
	StorageServiceName    string
	StorageServiceToken   string
	StorageGrantSecret    string
	StorageGrantTTL       time.Duration
	InternalServiceTokens map[string]string
}

func Load() Config {
	return Config{
		Addr:                  getEnv("SERVER_ADDR", ":8080"),
		DatabaseURL:           getEnv("DATABASE_URL", "postgres://mgl_messaging:postgres@127.0.0.1:5432/mgl_messaging?sslmode=disable"),
		JWTSecret:             getEnv("AMJIL_ID_JWT_SECRET", "change-me-in-production"),
		DevAuthEnabled:        getEnvBool("DEV_AUTH_ENABLED", false),
		AmjilIDBaseURL:        strings.TrimRight(getEnv("AMJIL_ID_BASE_URL", "http://127.0.0.1:4004"), "/"),
		AmjilIDClientID:       strings.TrimSpace(os.Getenv("AMJIL_ID_CLIENT_ID")),
		AmjilIDClientSecret:   strings.TrimSpace(os.Getenv("AMJIL_ID_CLIENT_SECRET")),
		AmjilIDClientAppMap:   parseClientAppMap(os.Getenv("AMJIL_ID_CLIENT_APP_MAP")),
		AuthCacheTTL:          getEnvDuration("AUTH_INTROSPECT_CACHE_TTL", 30*time.Second),
		AllowedOrigins:        getEnvList("CORS_ALLOWED_ORIGINS", []string{"http://127.0.0.1:5173", "http://localhost:5173"}),
		EventBusEnabled:       getEnvBool("EVENT_BUS_ENABLED", false),
		EventBusEndpoint:      getEnv("MGL_EVENT_BUS_ENDPOINT", "nats://127.0.0.1:4222"),
		EventBusUser:          getEnv("MGL_EVENT_BUS_USER", "mgl-messaging"),
		EventBusPassword:      strings.TrimSpace(os.Getenv("MGL_EVENT_BUS_PASSWORD")),
		EventBusToken:         strings.TrimSpace(os.Getenv("MGL_EVENT_BUS_TOKEN")),
		EventBusTLSCA:         strings.TrimSpace(os.Getenv("MGL_EVENT_BUS_TLS_CA")),
		WSHeartbeat:           30 * time.Second,
		WSTimeout:             60 * time.Second,
		WSMaxMsgSize:          getEnvInt64("WS_MAX_MESSAGE_SIZE", 65536),
		MaxSendQueue:          getEnvInt("WS_MAX_SEND_QUEUE", 128),
		MaxConnsPerUser:       getEnvInt("WS_MAX_CONNS_PER_USER", 10),
		HTTPMaxBodyBytes:      getEnvInt64("HTTP_MAX_BODY_BYTES", 1<<20), // 1 MiB
		MaxGroupMembers:       getEnvInt("MAX_GROUP_MEMBERS", 500),
		RecallWindow:          getEnvDuration("MESSAGE_RECALL_WINDOW", 2*time.Minute), // 0 disables time limit
		AuthzSecrets:          getEnvMap("APP_AUTHZ_SECRETS"),
		AuthzRequired:         getEnvBool("AUTHZ_REQUIRED", false),
		AuthzMaxTTL:           getEnvDuration("AUTHZ_MAX_TTL", 15*time.Minute),
		StorageInternalURL:    strings.TrimRight(os.Getenv("MGL_STORAGE_INTERNAL_URL"), "/"),
		StoragePublicURL:      strings.TrimRight(os.Getenv("MGL_STORAGE_PUBLIC_URL"), "/"),
		StorageServiceName:    getEnv("MGL_STORAGE_SERVICE_NAME", "mgl-messaging"),
		StorageServiceToken:   strings.TrimSpace(os.Getenv("MGL_STORAGE_SERVICE_TOKEN")),
		StorageGrantSecret:    strings.TrimSpace(os.Getenv("STORAGE_GRANT_SECRET")),
		StorageGrantTTL:       getEnvDuration("STORAGE_GRANT_TTL", 120*time.Second),
		InternalServiceTokens: parseServiceTokenMap(os.Getenv("INTERNAL_SERVICE_TOKENS")),
	}
}

// parseServiceTokenMap parses "appKey:secret,appKey2:secret2".
func parseServiceTokenMap(raw string) map[string]string {
	out := make(map[string]string)
	for _, part := range strings.Split(strings.TrimSpace(raw), ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, token, ok := strings.Cut(part, ":")
		if !ok {
			continue
		}
		name = strings.ToLower(strings.TrimSpace(name))
		token = strings.TrimSpace(token)
		if name != "" && token != "" {
			out[name] = token
		}
	}
	return out
}

// parseClientAppMap parses "clientID:app,clientID:app" (aligned with mgl-storage).
func parseClientAppMap(raw string) map[string]string {
	out := make(map[string]string)
	for _, part := range strings.Split(strings.TrimSpace(raw), ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		clientID, app, ok := strings.Cut(part, ":")
		if !ok {
			continue
		}
		clientID = strings.TrimSpace(clientID)
		app = strings.ToLower(strings.TrimSpace(app))
		if clientID != "" && app != "" {
			out[clientID] = app
		}
	}
	return out
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func getEnvBool(key string, fallback bool) bool {
	if v := os.Getenv(key); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return fallback
}

func getEnvInt(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return fallback
}

func getEnvInt64(key string, fallback int64) int64 {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return fallback
}

func getEnvDuration(key string, fallback time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return fallback
}

func getEnvList(key string, fallback []string) []string {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return fallback
	}
	return out
}

func getEnvMap(key string) map[string]string {
	out := make(map[string]string)
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return out
	}
	for _, entry := range strings.Split(raw, ",") {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k != "" && v != "" {
			out[k] = v
		}
	}
	return out
}
