package config

import (
	"fmt"
	"os"
	"strings"
)

// Env returns the environment variable value or fallback when unset/empty.
func Env(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

// Require returns a required environment variable or an error naming it.
func Require(key string) (string, error) {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return "", fmt.Errorf("required environment variable %s is not set", key)
	}
	return value, nil
}

// ListenAddr returns the HTTP listen address from PORT, defaulting to defaultPort.
func ListenAddr(defaultPort string) string {
	port := strings.TrimPrefix(Env("PORT", defaultPort), ":")
	return ":" + port
}
