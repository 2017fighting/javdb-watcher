//go:build testhooks

package main

import (
	"strings"
	"time"
)

func applyTestHooks(lookupEnv func(string) (string, bool), o *runtimeOverrides) {
	o.mteamHost = envOverride(lookupEnv, "JW_MTEAM_HOST", o.mteamHost)
	o.javdbHost = envOverride(lookupEnv, "JW_JAVDB_HOST", o.javdbHost)
	if d := databaseConnectBudget(lookupEnv); d > 0 {
		o.databaseConnectBudget = d
	}
}

// envOverride reads an optional test-injection override; empty or unset keeps
// the default.
func envOverride(lookupEnv func(string) (string, bool), key, fallback string) string {
	if value, ok := lookupEnv(key); ok {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return fallback
}

func databaseConnectBudget(lookupEnv func(string) (string, bool)) time.Duration {
	if value, ok := lookupEnv("JW_DATABASE_CONNECT_BUDGET"); ok {
		if d, err := time.ParseDuration(strings.TrimSpace(value)); err == nil && d > 0 {
			return d
		}
	}
	return 0
}
