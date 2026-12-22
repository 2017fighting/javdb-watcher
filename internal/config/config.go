package config

import (
	"fmt"
	"os"
	"strings"
)

// ValidationError is one reason configuration was refused. Field names the
// yaml path or environment variable so the operator can fix it directly.
type ValidationError struct {
	Field  string
	Reason string
}

type LogConfig struct {
	Level  string
	Format string
}

type Config struct {
	Log LogConfig

	JavDBToken  string
	DatabaseURL string
	QBTPassword string
	MTeamAPIKey string
}

func Load(path string, lookupEnv func(string) (string, bool)) (Config, []ValidationError) {
	cfg := Config{
		Log: LogConfig{Level: "info", Format: "json"},
	}
	var errs []ValidationError

	if _, err := os.ReadFile(path); err != nil {
		errs = append(errs, ValidationError{Field: "config", Reason: fmt.Sprintf("cannot read config file: %v", err)})
	}

	cfg.JavDBToken = envValue(lookupEnv, "JW_JAVDB_TOKEN")
	cfg.DatabaseURL = envValue(lookupEnv, "JW_DATABASE_URL")
	cfg.QBTPassword = envValue(lookupEnv, "JW_QBT_PASSWORD")
	cfg.MTeamAPIKey = envValue(lookupEnv, "JW_MTEAM_API_KEY")

	for _, required := range []struct {
		name  string
		value string
	}{
		{"JW_JAVDB_TOKEN", cfg.JavDBToken},
		{"JW_DATABASE_URL", cfg.DatabaseURL},
	} {
		if strings.TrimSpace(required.value) == "" {
			errs = append(errs, ValidationError{
				Field:  required.name,
				Reason: "required environment variable is missing",
			})
		}
	}

	return cfg, errs
}

func envValue(lookupEnv func(string) (string, bool), key string) string {
	value, ok := lookupEnv(key)
	if !ok {
		return ""
	}
	return value
}
