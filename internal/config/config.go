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
		WSMaxMsgSize:     65536,
		MaxSendQueue:     128,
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
		b, err := strconv.ParseBool(v)
		if err == nil {
			return b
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
