// Command telegram-service owns everything Telegram: it sends messages for an
// upstream app (navi) and turns the bot's webhook updates into calls back to it.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // the runtime image is scratch and has no zone database
)

const shutdownTimeout = 15 * time.Second

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	env := map[string]string{}
	for _, key := range []string{
		"TELEGRAM_BOT_TOKEN", "TELEGRAM_WEBHOOK_SECRET", "ALLOWED_SENDER_ID",
		"API_TOKEN", "NAVI_URL", "MESSAGE_URL", "DEFAULT_TZ",
	} {
		if env[key] = strings.TrimSpace(os.Getenv(key)); env[key] == "" {
			return fmt.Errorf("config: %s must be set", key)
		}
	}
	defaultTZ, err := time.LoadLocation(env["DEFAULT_TZ"])
	if err != nil {
		return fmt.Errorf("config: DEFAULT_TZ: %w", err)
	}
	addr := os.Getenv("HTTP_ADDR")
	if addr == "" {
		addr = ":8000"
	}

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	s := &server{
		webhookSecret:   env["TELEGRAM_WEBHOOK_SECRET"],
		allowedSenderID: env["ALLOWED_SENDER_ID"],
		apiToken:        env["API_TOKEN"],
		api:             newTelegram(env["TELEGRAM_BOT_TOKEN"], env["ALLOWED_SENDER_ID"]),
		navi: &navi{
			baseURL:    strings.TrimRight(env["NAVI_URL"], "/"),
			messageURL: env["MESSAGE_URL"],
			token:      env["API_TOKEN"],
			client:     &http.Client{Timeout: apiTimeout},
		},
		defaultTZ: defaultTZ,
		log:       log,
	}
	srv := &http.Server{Addr: addr, Handler: s.routes(), ReadHeaderTimeout: 10 * time.Second}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	log.Info("listening", "addr", addr)

	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("shutdown: %w", err)
	}
	return nil
}
