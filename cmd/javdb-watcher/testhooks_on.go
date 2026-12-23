//go:build testhooks

package main

import (
	"strings"
	"time"
)

func applyTestHooks(lookupEnv func(string) (string, bool), o *runtimeOverrides) {
	o.mteamHost = envOverride(lookupEnv, "JW_MTEAM_HOST", o.mteamHost)
	o.javdbHost = envOverride(lookupEnv, "JW_JAVDB_HOST", o.javdbHost)
	o.javdbMinInterval = javdbMinInterval(lookupEnv)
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

// javdbMinInterval lets test binaries turn the upstream pacer off (the fake
// JavDB answers instantly, and 1s per request would make every test crawl).
// Unset means 0; JW_JAVDB_MIN_INTERVAL restores a real interval when a test
// is about pacing.
func javdbMinInterval(lookupEnv func(string) (string, bool)) time.Duration {
	if value, ok := lookupEnv("JW_JAVDB_MIN_INTERVAL"); ok {
		if d, err := time.ParseDuration(strings.TrimSpace(value)); err == nil && d >= 0 {
			return d
		}
	}
	return 0
}

func databaseConnectBudget(lookupEnv func(string) (string, bool)) time.Duration {
	if value, ok := lookupEnv("JW_DATABASE_CONNECT_BUDGET"); ok {
		if d, err := time.ParseDuration(strings.TrimSpace(value)); err == nil && d > 0 {
			return d
		}
	}
	return 0
}
