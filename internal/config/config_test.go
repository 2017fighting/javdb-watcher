package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeTempConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func envLookup(values map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		v, ok := values[key]
		return v, ok
	}
}

func TestLoadDefaults(t *testing.T) {
	cfg, errs := Load(writeTempConfig(t, `javdb:
  list_id: k4EVE4
qbt:
  url: http://qbittorrent.example:8082
`), envLookup(map[string]string{
		"JW_JAVDB_TOKEN":  "tok",
		"JW_DATABASE_URL": "postgres://db/javdb",
	}))
	if len(errs) != 0 {
		t.Fatalf("unexpected validation errors: %+v", errs)
	}
	if cfg.JavDB.ListID != "k4EVE4" {
		t.Errorf("list_id = %q", cfg.JavDB.ListID)
	}
	if cfg.QBT.URL != "http://qbittorrent.example:8082" || cfg.QBT.Category != "jav" || cfg.QBT.Username != "" {
		t.Errorf("qbt defaults/values wrong: %+v", cfg.QBT)
	}
	if !cfg.MTeam.Enabled {
		t.Errorf("mteam enabled = false by default, want true")
	}
	if cfg.Loop.Poll != 15*time.Minute || cfg.Loop.Subscription != 15*time.Minute || cfg.Loop.MaxPerRound != 10 {
		t.Errorf("loop defaults wrong: %+v", cfg.Loop)
	}
	if cfg.HTTP.MetricsListen != ":9108" {
		t.Errorf("metrics_listen = %q", cfg.HTTP.MetricsListen)
	}
	if cfg.Log.Level != "info" || cfg.Log.Format != "json" {
		t.Errorf("log defaults wrong: %+v", cfg.Log)
	}
	if cfg.JavDBToken != "tok" || cfg.DatabaseURL != "postgres://db/javdb" {
		t.Errorf("env values not loaded")
	}
}

func TestLoadMTeamExplicitlyDisabled(t *testing.T) {
	cfg, errs := Load(writeTempConfig(t, `javdb:
  list_id: k4EVE4
qbt:
  url: http://qbittorrent.example:8082
mteam:
  enabled: false
`), envLookup(map[string]string{
		"JW_JAVDB_TOKEN":  "tok",
		"JW_DATABASE_URL": "postgres://db/javdb",
	}))
	if len(errs) != 0 {
		t.Fatalf("unexpected validation errors: %+v", errs)
	}
	if cfg.MTeam.Enabled {
		t.Errorf("mteam enabled = true, want false when explicitly disabled")
	}
}

func TestLoadFullConfig(t *testing.T) {
	cfg, errs := Load(writeTempConfig(t, `javdb:
  list_id: k4EVE4
subscriptions:
  - id: EvkJ
    note: 佳苗るか
qbt:
  url: https://qbittorrent.example:8443
  username: admin
  category: jav-custom
mteam:
  enabled: true
loop:
  poll: 0
  subscription: 2h
  max_per_round: 500
http:
  metrics_listen: ":9999"
log:
  level: debug
  format: text
`), envLookup(map[string]string{
		"JW_JAVDB_TOKEN":   "tok",
		"JW_DATABASE_URL":  "postgres://db/javdb",
		"JW_QBT_PASSWORD":  "qbt-pass",
		"JW_MTEAM_API_KEY": "mteam-key",
	}))
	if len(errs) != 0 {
		t.Fatalf("unexpected validation errors: %+v", errs)
	}
	if len(cfg.Subscriptions) != 1 || cfg.Subscriptions[0] != (Subscription{ActressActorID: "EvkJ", Note: "佳苗るか"}) {
		t.Errorf("subscriptions = %+v", cfg.Subscriptions)
	}
	if cfg.QBT != (QBTConfig{URL: "https://qbittorrent.example:8443", Username: "admin", Category: "jav-custom"}) {
		t.Errorf("qbt = %+v", cfg.QBT)
	}
	if !cfg.MTeam.Enabled {
		t.Errorf("mteam enabled = false")
	}
	if cfg.Loop.Poll != 0 || cfg.Loop.Subscription != 2*time.Hour || cfg.Loop.MaxPerRound != 500 {
		t.Errorf("loop = %+v", cfg.Loop)
	}
	if cfg.HTTP.MetricsListen != ":9999" || cfg.Log.Level != "debug" || cfg.Log.Format != "text" {
		t.Errorf("http/log = %+v / %+v", cfg.HTTP, cfg.Log)
	}
	if cfg.QBTPassword != "qbt-pass" || cfg.MTeamAPIKey != "mteam-key" {
		t.Errorf("optional env values not loaded")
	}
}
