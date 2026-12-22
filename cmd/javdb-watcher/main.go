package main

import (
	"flag"
	"log/slog"
	"os"
	"strings"

	"github.com/2017fighting/javdb-watcher/internal/config"
)

func main() {
	configPath := flag.String("config", "/etc/javdb-watcher/config.yaml", "path to config.yaml")
	flag.Parse()

	cfg, errs := config.Load(*configPath, os.LookupEnv)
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
		os.Exit(1)
	}

	logger.Info("configuration loaded", "log_level", cfg.Log.Level, "log_format", cfg.Log.Format)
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
