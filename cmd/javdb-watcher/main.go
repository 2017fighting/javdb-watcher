package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/2017fighting/javdb-watcher/internal/appapi"
	"github.com/2017fighting/javdb-watcher/internal/config"
	"github.com/2017fighting/javdb-watcher/internal/store"
)

var (
	connectBudget           = 60 * time.Second
	javdbHost               = appapi.DefaultHost
	logOutput     io.Writer = os.Stdout
)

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
		handler = slog.NewTextHandler(logOutput, handlerOpts)
	} else {
		handler = slog.NewJSONHandler(logOutput, handlerOpts)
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

	client := &appapi.Client{
		Host:     javdbHost,
		Token:    cfg.JavDBToken,
		Identity: appapi.DefaultIdentity(),
		Devices:  appapi.NewDeviceManager(),
	}
	if !checkJavDB(context.Background(), client, cfg.JavDB.ListID, logger) {
		logger.Error("startup checks failed", "invalid", 1)
		return 1
	}

	st, err := store.Open(context.Background(), cfg.DatabaseURL, connectBudget)
	if err != nil {
		logger.Error("database startup failed", "field", "JW_DATABASE_URL", "reason", err.Error())
		return 1
	}
	logger.Info("database ready")
	st.Close()
	return 0
}

func checkJavDB(ctx context.Context, client *appapi.Client, listID string, logger *slog.Logger) bool {
	lists, err := client.Lists(ctx)
	if err != nil {
		code := appapi.Classify(err)
		field := "javdb"
		if code == appapi.CodeAuth {
			field = "JW_JAVDB_TOKEN"
		}
		logger.Error("JavDB startup check failed",
			"field", field,
			"reason", err.Error(),
			"error_code", code,
			"permanent", appapi.IsPermanent(err),
		)
		return false
	}
	for _, list := range lists {
		if list.ID == listID {
			logger.Info("JavDB startup check passed", "list_id", listID, "list_count", len(lists))
			return true
		}
	}
	reason := fmt.Sprintf("list_id %q not found in upstream lists (saw %d)", listID, len(lists))
	logger.Error("JavDB list_id not found",
		"field", "javdb.list_id",
		"reason", reason,
		"list_id", listID,
		"list_count", len(lists),
	)
	return false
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
