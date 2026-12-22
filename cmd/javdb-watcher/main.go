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
		ReplaceAttr: func(_ []string, attr slog.Attr) slog.Attr {
			if attr.Key == slog.LevelKey {
				if level, ok := attr.Value.Any().(slog.Level); ok {
					attr.Value = slog.StringValue(strings.ToLower(level.String()))
				}
			}
			return attr
		},
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, handlerOpts))

	if len(errs) > 0 {
		for _, err := range errs {
			logger.Error("invalid configuration", "field", err.Field, "reason", err.Reason)
		}
		logger.Error("configuration rejected", "invalid", len(errs))
		os.Exit(1)
	}

	logger.Info("configuration loaded", "log_level", cfg.Log.Level, "log_format", cfg.Log.Format)
}
