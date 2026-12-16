package config

import (
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Addr             string
	DatabaseURL      string
	JWTSecret        string
	DevAuthEnabled   bool
	AllowedOrigins   []string
	EventBusEnabled  bool
	EventBusEndpoint string
	EventBusSubject  string
	WSHeartbeat      time.Duration
	WSTimeout        time.Duration
	WSMaxMsgSize     int64
	MaxSendQueue     int
	MaxConnsPerUser  int
	HTTPMaxBodyBytes int64
	MaxGroupMembers  int
	RecallWindow     time.Duration
}

func Load() Config {
	return Config{
		Addr:             getEnv("SERVER_ADDR", ":8080"),
		DatabaseURL:      getEnv("DATABASE_URL", "postgres://mgl_messaging:postgres@127.0.0.1:5432/mgl_messaging?sslmode=disable"),
		JWTSecret:        getEnv("AMJIL_ID_JWT_SECRET", "change-me-in-production"),
		DevAuthEnabled:   getEnvBool("DEV_AUTH_ENABLED", false),
		AllowedOrigins:   getEnvList("CORS_ALLOWED_ORIGINS", []string{"*"}),
		EventBusEnabled:  getEnvBool("EVENT_BUS_ENABLED", false),
		EventBusEndpoint: getEnv("MGL_EVENT_BUS_ENDPOINT", "nats://127.0.0.1:4222"),
		EventBusSubject:  getEnv("MGL_EVENT_BUS_PREFIX", "mgl.messaging"),
		WSHeartbeat:      30 * time.Second,
		WSTimeout:        60 * time.Second,
		WSMaxMsgSize:     getEnvInt64("WS_MAX_MESSAGE_SIZE", 65536),
		MaxSendQueue:     getEnvInt("WS_MAX_SEND_QUEUE", 128),
		MaxConnsPerUser:  getEnvInt("WS_MAX_CONNS_PER_USER", 10),
		HTTPMaxBodyBytes: getEnvInt64("HTTP_MAX_BODY_BYTES", 1<<20), // 1 MiB
		MaxGroupMembers:  getEnvInt("MAX_GROUP_MEMBERS", 500),
		RecallWindow:     getEnvDuration("MESSAGE_RECALL_WINDOW", 2*time.Minute), // 0 disables time limit
	}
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
