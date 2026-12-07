// Command forwarder drains the relay SQS queue into the Prow hook.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sqs"

	"github.com/3scale-sre/test-infra/github-webhook-relay/internal/forwarder"
)

const (
	healthAddr = ":8081" // default; HEALTH_ADDR overrides (used by the integration test)
	// The loop turns at least every ~35 s even while AWS or the hook is failing.
	healthMaxAge = 3 * time.Minute
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("forwarder failed", "error", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	queueURL := os.Getenv("QUEUE_URL")
	hookURL := os.Getenv("HOOK_URL")
	if queueURL == "" || hookURL == "" {
		return errors.New("QUEUE_URL and HOOK_URL are required")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Credentials come from the default chain: AWS_ROLE_ARN and
	// AWS_WEB_IDENTITY_TOKEN_FILE select web identity; the token file is re-read.
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return err
	}
	f := &forwarder.Forwarder{
		Queue:   forwarder.SQS{Client: sqs.NewFromConfig(cfg), URL: queueURL},
		HookURL: hookURL,
		Client:  forwarder.NewHTTPClient(),
		Log:     log,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		if !f.Healthy(healthMaxAge) {
			http.Error(w, "loop stalled", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	addr := os.Getenv("HEALTH_ADDR")
	if addr == "" {
		addr = healthAddr
	}
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("health server failed", "error", err)
		}
	}()

	log.Info("started", "hook_url", hookURL)
	err = f.Run(ctx)
	log.Info("stopping")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	return err
}
