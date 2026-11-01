package core

import (
	"strconv"
	"strings"
)

// PublicLogVariable recognizes ordinary diagnostic settings by both name and value.
// Unknown variables remain private; a numeric credential must never be mistaken for a port.
// This affects log matching only, not variable storage, reveal APIs or build secret mounts.
func PublicLogVariable(key, value string) bool {
	switch key {
	case "PORT", "APP_PORT", "HTTP_PORT", "HTTPS_PORT", "SERVER_PORT", "TCP_PORT", "UDP_PORT",
		"METRICS_PORT", "HEALTH_PORT", "DB_PORT", "DATABASE_PORT", "POSTGRES_PORT", "PGPORT",
		"MYSQL_PORT", "REDIS_PORT", "MONGO_PORT", "MONGODB_PORT":
		if len(value) == 0 || len(value) > 5 {
			return false
		}
		for _, c := range value {
			if c < '0' || c > '9' {
				return false
			}
		}
		port, err := strconv.Atoi(value)
		return err == nil && port <= 65535
	case "NODE_ENV":
		switch value {
		case "production", "development", "test":
			return true
		}
	case "LOG_LEVEL":
		switch strings.ToLower(value) {
		case "trace", "debug", "info", "warn", "warning", "error", "fatal", "panic", "silent", "off":
			return true
		}
	}
	return false
}
