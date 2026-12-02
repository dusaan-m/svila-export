package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/joho/godotenv"
	"golang.org/x/term"

	"github.com/dusaan-m/svila-export/internal/auth"
	"github.com/dusaan-m/svila-export/internal/config"
	"github.com/dusaan-m/svila-export/internal/crypto"
	"github.com/dusaan-m/svila-export/internal/db"
	"github.com/dusaan-m/svila-export/internal/ffmpeg"
	"github.com/dusaan-m/svila-export/internal/hls"
	"github.com/dusaan-m/svila-export/internal/jobs"
	"github.com/dusaan-m/svila-export/internal/notify"
	"github.com/dusaan-m/svila-export/internal/sse"
	"github.com/dusaan-m/svila-export/internal/svila"
	"github.com/dusaan-m/svila-export/internal/web"
	"github.com/dusaan-m/svila-export/internal/youtube"
)

func main() {
	// Load optional .env without overriding already-set environment variables.
	_ = godotenv.Load()

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))

	subcmd := "serve"
	args := os.Args[1:]
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		subcmd = args[0]
		args = args[1:]
	}

	var err error
	switch subcmd {
	case "serve":
		err = runServe(args, logger)
	case "reset-password":
		err = runResetPassword(args)
	case "healthcheck":
		err = runHealthcheck(args)
	case "-h", "--help", "help":
		printUsage()
		return
	default:
		printUsage()
		err = fmt.Errorf("unknown subcommand %q", subcmd)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Fprintln(os.Stderr, "Usage: svila-export [serve|reset-password|healthcheck]")
	fmt.Fprintln(os.Stderr, "  serve            Start the Svila Export HTTP server (default)")
	fmt.Fprintln(os.Stderr, "  reset-password   Reset a user's password and revoke active sessions")
	fmt.Fprintln(os.Stderr, "  healthcheck      Probe /healthz on localhost")
}

func runServe(args []string, logger *slog.Logger) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}

	if err := os.MkdirAll(cfg.DataDir, 0o750); err != nil {
		return fmt.Errorf("create DATA_DIR %q: %w", cfg.DataDir, err)
	}
	if err := os.MkdirAll(cfg.JobsDir(), 0o750); err != nil {
		return fmt.Errorf("create jobs dir %q: %w", cfg.JobsDir(), err)
	}

	sealer, err := crypto.NewSealer(cfg.EncryptionKey)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	store, err := db.Open(ctx, cfg.DBPath())
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := store.Close(); closeErr != nil {
			logger.Error("close sqlite", "err", closeErr)
		}
	}()

	seeded, err := auth.SeedOwnerIfEmpty(ctx, store, sealer, cfg)
	if err != nil {
		return err
	}
	if seeded {
		logger.Info("seeded initial owner account", "username", cfg.OwnerUsername)
	}

	if cleaned, err := store.DeleteExpiredSessions(ctx, time.Now().UTC()); err != nil {
		logger.Warn("cleanup expired sessions failed", "err", err)
	} else if cleaned > 0 {
		logger.Info("cleaned expired sessions", "count", cleaned)
	}

	proxyCfg := auth.NewProxyConfig(cfg.TrustedProxies)
	sessionMgr := auth.NewManager(store, proxyCfg)
	limiter := auth.NewLoginLimiter()

	sseHub := sse.NewHub()
	svilaClient := svila.NewClient(svila.ClientOptions{})
	hlsDownloader := hls.NewDownloader(nil)
	ffmpegRunner := ffmpeg.NewRunner(cfg.FFmpegPath)

	notifySvc := notify.NewService(notify.ServiceOptions{
		Store:   store,
		Sealer:  sealer,
		BaseURL: cfg.BaseURL,
		Logger:  logger,
	})
	if err := notifySvc.EnsureVAPIDKeys(ctx); err != nil {
		return fmt.Errorf("initialize web push VAPID keys: %w", err)
	}

	ytService := youtube.NewService(youtube.ServiceOptions{
		ClientID:     cfg.YouTubeClientID,
		ClientSecret: cfg.YouTubeClientSecret,
		BaseURL:      cfg.BaseURL,
		Store:        store,
		Sealer:       sealer,
		Logger:       logger,
		OnAuthInvalid: func(userID string, _ error) {
			notifySvc.NotifyYouTubeAuthExpiredAsync(userID)
		},
	})
	jobManager := jobs.NewManager(jobs.ManagerConfig{
		Store:         store,
		Sealer:        sealer,
		DataDir:       cfg.DataDir,
		JobsDir:       cfg.JobsDir(),
		Resolver:      svilaClient,
		Downloader:    hlsDownloader,
		Remuxer:       ffmpegRunner,
		Uploader:      ytService,
		PlaylistAdder: ytService,
		StatusChecker: ytService,
		Notifier:      notifySvc,
		Logger:        logger,
	})

	webServer, err := web.NewServer(web.Dependencies{
		Config:   cfg,
		Store:    store,
		Sealer:   sealer,
		Proxy:    proxyCfg,
		Sessions: sessionMgr,
		Limiter:  limiter,
		Jobs:     jobManager,
		YouTube:  ytService,
		Library:  svilaClient,
		Notify:   notifySvc,
		SSE:      sseHub,
		Logger:   logger,
	})
	if err != nil {
		return err
	}

	recovery, err := jobManager.RecoverOnStartup(ctx)
	if err != nil {
		return fmt.Errorf("startup crash recovery: %w", err)
	}
	if recovery.RequeuedCount > 0 || recovery.ReadyCount > 0 || recovery.FailedCount > 0 || recovery.ResumedYouTubeCount > 0 || recovery.ResumedWaitingSvilaCount > 0 {
		logger.Info("recovered interrupted jobs on startup",
			"requeued", recovery.RequeuedCount,
			"ready", recovery.ReadyCount,
			"failed", recovery.FailedCount,
			"resumed_youtube", recovery.ResumedYouTubeCount,
			"resumed_waiting_svila", recovery.ResumedWaitingSvilaCount,
		)
	}

	jobManager.Start(ctx)

	var bgWG sync.WaitGroup
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		runYouTubeExpiryWatcher(ctx, notifySvc, logger)
	}()

	httpServer := &http.Server{
		Addr:              cfg.ListenAddr(),
		Handler:           webServer,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("server listening", "addr", cfg.ListenAddr(), "base_url", cfg.BaseURL, "data_dir", cfg.DataDir)
		if serveErr := httpServer.ListenAndServe(); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
			return
		}
		errCh <- nil
	}()

	drain := func(drainCtx context.Context, warnIncomplete bool) {
		sseHub.Close()
		if err := jobManager.Stop(drainCtx); err != nil && warnIncomplete {
			logger.Warn("job worker stop incomplete", "err", err)
		}
		bgWG.Wait()
		if err := notifySvc.Wait(drainCtx); err != nil && warnIncomplete {
			logger.Warn("web push notification drain incomplete", "err", err)
		}
	}

	select {
	case serveErr := <-errCh:
		stop()
		stopCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		drain(stopCtx, false)
		return serveErr
	case <-ctx.Done():
		logger.Info("shutdown signal received, draining connections")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		sseHub.Close()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			drain(shutdownCtx, false)
			return fmt.Errorf("graceful shutdown: %w", err)
		}
		drain(shutdownCtx, true)
		return <-errCh
	}
}

func runYouTubeExpiryWatcher(ctx context.Context, notifySvc *notify.Service, logger *slog.Logger) {
	if _, err := notifySvc.CheckYouTubeExpiryWarnings(ctx); err != nil && ctx.Err() == nil {
		logger.Warn("initial youtube expiry warning check failed", "err", err)
	}

	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := notifySvc.CheckYouTubeExpiryWarnings(ctx); err != nil && ctx.Err() == nil {
				logger.Warn("periodic youtube expiry warning check failed", "err", err)
			}
		}
	}
}

func runResetPassword(args []string) error {
	fs := flag.NewFlagSet("reset-password", flag.ContinueOnError)
	username := fs.String("username", "", "username to reset")
	password := fs.String("password", "", "new password (prompted if omitted)")
	dataDir := fs.String("data-dir", "", "data directory containing app.db (defaults to DATA_DIR or /data)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	targetUser := strings.TrimSpace(*username)
	if targetUser == "" {
		return errors.New("--username is required")
	}

	resolvedDataDir := strings.TrimSpace(*dataDir)
	if resolvedDataDir == "" {
		resolvedDataDir = config.LoadDataDir()
	}

	newPassword := *password
	if newPassword == "" {
		var err error
		newPassword, err = readNewPassword()
		if err != nil {
			return err
		}
	}
	if newPassword == "" {
		return errors.New("password must not be empty")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	dbPath := filepath.Join(resolvedDataDir, "app.db")
	if _, err := os.Stat(dbPath); err != nil {
		return fmt.Errorf("database not found at %q: %w", dbPath, err)
	}

	store, err := db.Open(ctx, dbPath)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()

	hash, err := crypto.HashPassword(newPassword)
	if err != nil {
		return err
	}

	user, err := store.ResetUserPassword(ctx, targetUser, hash)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return fmt.Errorf("user %q not found", targetUser)
		}
		return err
	}

	fmt.Printf("Password reset for %q; all active sessions invalidated.\n", user.Username)
	return nil
}

func readNewPassword() (string, error) {
	fd := int(os.Stdin.Fd())
	if term.IsTerminal(fd) {
		fmt.Fprint(os.Stderr, "New password: ")
		first, err := term.ReadPassword(fd)
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", fmt.Errorf("read password: %w", err)
		}
		fmt.Fprint(os.Stderr, "Confirm password: ")
		second, err := term.ReadPassword(fd)
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", fmt.Errorf("read password confirmation: %w", err)
		}
		if string(first) != string(second) {
			return "", errors.New("passwords do not match")
		}
		return string(first), nil
	}

	reader := bufio.NewReader(os.Stdin)
	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("read password from stdin: %w", err)
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func runHealthcheck(args []string) error {
	fs := flag.NewFlagSet("healthcheck", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}

	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" {
		port = config.DefaultPort
	}

	return checkHealthURL("http://127.0.0.1:" + port + "/healthz")
}

func checkHealthURL(targetURL string) error {
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(targetURL)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthcheck returned status %d", resp.StatusCode)
	}
	return nil
}
