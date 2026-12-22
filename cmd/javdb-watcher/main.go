package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/2017fighting/javdb-watcher/internal/config"
	"github.com/2017fighting/javdb-watcher/internal/store"
)

var connectBudget = 60 * time.Second

func main() {
	os.Exit(run(os.Args[1:], os.LookupEnv))
}

func run(args []string, lookupEnv func(string) (string, bool)) int {
	fs := flag.NewFlagSet("javdb-watcher", flag.ContinueOnError)
	configPath := fs.String("config", "/etc/javdb-watcher/config.yaml", "path to config.yaml")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	cfg, errs := config.Load(*configPath, lookupEnv)
	handlerOpts := &slog.HandlerOptions{
		Level: parseLogLevel(cfg.Log.Level),
		ReplaceAttr: func(_ []string, attr slog.Attr) slog.Attr {
			if attr.Key == slog.LevelKey {
				if level, ok := attr.Value.Any().(slog.Level); ok {
					attr.Value = slog.StringValue(strings.ToLower(level.String()))
				}
			}
			return attr
		},
	}
	var handler slog.Handler
	if cfg.Log.Format == "text" {
		handler = slog.NewTextHandler(os.Stdout, handlerOpts)
	} else {
		handler = slog.NewJSONHandler(os.Stdout, handlerOpts)
	}
	logger := slog.New(handler)

	if len(errs) > 0 {
		for _, err := range errs {
			logger.Error("invalid configuration", "field", err.Field, "reason", err.Reason)
		}
		logger.Error("configuration rejected", "invalid", len(errs))
		return 1
	}

	logger.Info("configuration loaded", "log_level", cfg.Log.Level, "log_format", cfg.Log.Format)

	st, err := store.Open(context.Background(), cfg.DatabaseURL, connectBudget)
	if err != nil {
		logger.Error("database startup failed", "field", "JW_DATABASE_URL", "reason", err.Error())
		return 1
	}
	logger.Info("database ready")
	st.Close()
	return 0
}

func parseLogLevel(level string) slog.Level {
	switch level {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
