package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/2017fighting/javdb-watcher/internal/appapi"
	"github.com/2017fighting/javdb-watcher/internal/config"
	"github.com/2017fighting/javdb-watcher/internal/mteam"
	"github.com/2017fighting/javdb-watcher/internal/obs"
	"github.com/2017fighting/javdb-watcher/internal/pause"
	"github.com/2017fighting/javdb-watcher/internal/poll"
	"github.com/2017fighting/javdb-watcher/internal/qbittorrent"
	"github.com/2017fighting/javdb-watcher/internal/store"
	"github.com/2017fighting/javdb-watcher/internal/subscribe"
)

const defaultConnectBudget = 60 * time.Second

func main() {
	os.Exit(runServe(os.Args[1:], os.LookupEnv))
}

type app struct {
	cfg     config.Config
	dryRun  bool
	logger  *slog.Logger
	store   *store.Store
	javdb   *appapi.Client
	mteam   poll.MTeam
	qbt     *qbittorrent.Client
	metrics *obs.Metrics
	paused  *pause.Controller
}

func startup(args []string, lookupEnv func(string) (string, bool)) (*app, int) {
	fs := flag.NewFlagSet("javdb-watcher", flag.ContinueOnError)
	configPath := fs.String("config", "/etc/javdb-watcher/config.yaml", "path to config.yaml")
	dryRun := fs.Bool("dry-run", false, "read upstream and log decisions without writing")
	if err := fs.Parse(args); err != nil {
		return nil, 2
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
		return nil, 1
	}

	logger.Info("configuration loaded", "log_level", cfg.Log.Level, "log_format", cfg.Log.Format, "dry_run", *dryRun)

	metrics := obs.New()
	metrics.SetDryRun(*dryRun)
	paused := pause.New(metrics, logger)
	mteamConfigured := cfg.MTeam.Enabled && strings.TrimSpace(cfg.MTeamAPIKey) != ""
	metrics.SetMTeamConfigured(mteamConfigured)
	mteamHost := envOverride(lookupEnv, "JW_MTEAM_HOST", mteam.DefaultHost)
	var mteamClient poll.MTeam
	if mteamConfigured {
		mteamClient = mteam.New(mteam.Options{
			Host:   mteamHost,
			APIKey: cfg.MTeamAPIKey,
			Observer: func(result string) {
				metrics.RecordUpstream("mteam", result)
			},
		})
	} else {
		logger.Warn("M-Team is not configured; continuing with JavDB magnets only", "mteam_configured", false, "dry_run", *dryRun)
	}

	javdbHost := envOverride(lookupEnv, "JW_JAVDB_HOST", appapi.DefaultHost)
	client := &appapi.Client{
		Host:     javdbHost,
		Token:    cfg.JavDBToken,
		Identity: appapi.DefaultIdentity(),
		Devices:  appapi.NewDeviceManager(),
	}
	if !checkJavDB(context.Background(), client, cfg.JavDB.ListID, *dryRun, logger) {
		logger.Error("startup checks failed", "invalid", 1)
		return nil, 1
	}

	st, err := store.Open(context.Background(), cfg.DatabaseURL, databaseConnectBudget(lookupEnv))
	if err != nil {
		logger.Error("database startup failed", "field", "JW_DATABASE_URL", "reason", err.Error())
		logger.Error("startup checks failed", "invalid", 1)
		return nil, 1
	}

	qbtClient := qbittorrent.NewClient(cfg.QBT.URL, cfg.QBT.Username, cfg.QBTPassword, nil)
	if err := qbtClient.Login(context.Background()); err != nil {
		logger.Error("qBittorrent login failed", "field", "qbt", "reason", err.Error())
		logger.Error("startup checks failed", "invalid", 1)
		st.Close()
		return nil, 1
	}
	logger.Info("qBittorrent login verified", "field", "qbt", "dry_run", *dryRun)

	return &app{
		cfg:     cfg,
		dryRun:  *dryRun,
		logger:  logger,
		store:   st,
		javdb:   client,
		mteam:   mteamClient,
		qbt:     qbtClient,
		metrics: metrics,
		paused:  paused,
	}, 0
}

// loopTicker is the minimal ticker surface the runtime loops need. Tests
// inject a manual clock so they can advance an explicit tick without sleeping.
type loopTicker interface {
	Chan() <-chan time.Time
	Stop()
}

type loopClock interface {
	NewTicker(time.Duration) loopTicker
}

type wallClock struct{}

type wallTicker struct{ t *time.Ticker }

func (t wallTicker) Chan() <-chan time.Time { return t.t.C }
func (t wallTicker) Stop()                  { t.t.Stop() }

func (wallClock) NewTicker(d time.Duration) loopTicker {
	return wallTicker{t: time.NewTicker(d)}
}

type runtimeApp struct {
	*app
	pollLoop          *poll.Loop
	subscribeLoop     *subscribe.Loop
	server            *http.Server
	listener          net.Listener
	ctx               context.Context
	cancel            context.CancelFunc
	wg                sync.WaitGroup
	clock             loopClock
	onRoundDone       func(loop string)
	pollLoopDone      chan struct{}
	subscribeLoopDone chan struct{}
}

func newRuntimeApp(a *app) *runtimeApp {
	ctx, cancel := context.WithCancel(context.Background())
	return &runtimeApp{
		app:               a,
		ctx:               ctx,
		cancel:            cancel,
		clock:             wallClock{},
		pollLoopDone:      make(chan struct{}),
		subscribeLoopDone: make(chan struct{}),
		pollLoop: poll.New(poll.Options{
			ListID:      a.cfg.JavDB.ListID,
			Category:    a.cfg.QBT.Category,
			MaxPerRound: a.cfg.Loop.MaxPerRound,
			DryRun:      a.dryRun,
			JavDB:       a.javdb,
			MTeam:       a.mteam,
			QBT:         a.qbt,
			Store:       a.store,
			Metrics:     a.metrics,
			Logger:      a.logger,
			Pause:       a.paused,
		}),
		subscribeLoop: subscribe.New(subscribe.Options{
			Subscriptions: a.cfg.Subscriptions,
			Category:      a.cfg.QBT.Category,
			MaxPerRound:   a.cfg.Loop.MaxPerRound,
			DryRun:        a.dryRun,
			JavDB:         a.javdb,
			MTeam:         a.mteam,
			QBT:           a.qbt,
			Store:         a.store,
			Metrics:       a.metrics,
			Logger:        a.logger,
			Pause:         a.paused,
		}),
	}
}

func (rt *runtimeApp) start() error {
	ln, err := net.Listen("tcp", rt.cfg.HTTP.MetricsListen)
	if err != nil {
		return err
	}
	if rt.clock == nil {
		rt.clock = wallClock{}
	}
	rt.listener = ln
	rt.server = &http.Server{Handler: rt.metrics.Handler()}
	rt.wg.Add(1)
	go func() {
		defer rt.wg.Done()
		if err := rt.server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			rt.logger.Error("metrics server stopped", "error", err.Error())
		}
	}()
	if rt.cfg.Loop.Poll > 0 {
		rt.wg.Add(1)
		go func() {
			defer rt.wg.Done()
			defer close(rt.pollLoopDone)
			rt.runPollLoop()
		}()
	} else {
		close(rt.pollLoopDone)
	}
	if rt.cfg.Loop.Subscription > 0 {
		rt.wg.Add(1)
		go func() {
			defer rt.wg.Done()
			defer close(rt.subscribeLoopDone)
			rt.runSubscriptionLoop()
		}()
	} else {
		close(rt.subscribeLoopDone)
	}
	return nil
}

func (rt *runtimeApp) notifyRound(loop string) {
	if rt.onRoundDone != nil {
		rt.onRoundDone(loop)
	}
}

func (rt *runtimeApp) runPollLoop() {
	rt.pollLoop.Round(rt.ctx)
	rt.notifyRound("poll")
	ticker := rt.clock.NewTicker(rt.cfg.Loop.Poll)
	defer ticker.Stop()
	for {
		select {
		case <-rt.ctx.Done():
			return
		case <-rt.paused.Done():
			return
		case <-ticker.Chan():
			rt.pollLoop.Round(rt.ctx)
			rt.notifyRound("poll")
		}
	}
}

func (rt *runtimeApp) runSubscriptionLoop() {
	rt.subscribeLoop.Round(rt.ctx)
	rt.notifyRound("subscription")
	ticker := rt.clock.NewTicker(rt.cfg.Loop.Subscription)
	defer ticker.Stop()
	for {
		select {
		case <-rt.ctx.Done():
			return
		case <-rt.paused.Done():
			return
		case <-ticker.Chan():
			rt.subscribeLoop.Round(rt.ctx)
			rt.notifyRound("subscription")
		}
	}
}

func (rt *runtimeApp) stop(ctx context.Context) {
	rt.cancel()
	if rt.server != nil {
		_ = rt.server.Shutdown(ctx)
	}
	done := make(chan struct{})
	go func() {
		rt.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		if rt.server != nil {
			_ = rt.server.Close()
		}
	}
	rt.store.Close()
}

func runServe(args []string, lookupEnv func(string) (string, bool)) int {
	a, code := startup(args, lookupEnv)
	if code != 0 {
		return code
	}
	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	rt := newRuntimeApp(a)
	if err := rt.start(); err != nil {
		a.logger.Error("metrics listener failed", "field", "http.metrics_listen", "reason", err.Error())
		a.logger.Error("startup checks failed", "invalid", 1)
		a.store.Close()
		return 1
	}
	a.logger.Info("javdb-watcher started",
		"metrics_listen", rt.listener.Addr().String(),
		"poll_interval", a.cfg.Loop.Poll.String(),
		"subscription_interval", a.cfg.Loop.Subscription.String(),
		"dry_run", a.dryRun,
	)

	<-sigCtx.Done()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rt.stop(shutdownCtx)
	return 0
}

func checkJavDB(ctx context.Context, client *appapi.Client, listID string, dryRun bool, logger *slog.Logger) bool {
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
			"dry_run", dryRun,
		)
		return false
	}
	for _, list := range lists {
		if list.ID == listID {
			logger.Info("JavDB startup check passed", "list_id", listID, "list_count", len(lists), "dry_run", dryRun)
			return true
		}
	}
	reason := fmt.Sprintf("list_id %q not found in upstream lists (saw %d)", listID, len(lists))
	logger.Error("JavDB list_id not found",
		"field", "javdb.list_id",
		"reason", reason,
		"list_id", listID,
		"list_count", len(lists),
		"dry_run", dryRun,
	)
	return false
}

// envOverride reads an optional operational override; empty or unset keeps
// the default. Tests use the same binary-level entry points to point at fake
// upstreams instead of package globals.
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
	return defaultConnectBudget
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
