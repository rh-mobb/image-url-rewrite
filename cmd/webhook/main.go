// Command webhook runs the image-url-rewrite mutating admission webhook.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/rh-mobb/image-url-rewrite/internal/certs"
	"github.com/rh-mobb/image-url-rewrite/internal/rules"
	"github.com/rh-mobb/image-url-rewrite/internal/webhook"
)

func main() {
	if err := run(); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		addr           = flag.String("addr", ":8443", "HTTPS listen address")
		certFile       = flag.String("tls-cert", "/etc/webhook/certs/tls.crt", "TLS certificate file")
		keyFile        = flag.String("tls-key", "/etc/webhook/certs/tls.key", "TLS key file")
		rulesFile      = flag.String("rules", "/etc/image-url-rewrite/rules.yaml", "rewrite rules YAML file (mounted ConfigMap)")
		reloadInterval = flag.Duration("reload-interval", 10*time.Second, "how often to check the rules file for changes")
		ownNamespace   = flag.String("webhook-namespace", os.Getenv("POD_NAMESPACE"), "namespace the webhook runs in; always excluded")
		excludeNames   = flag.String("exclude-namespaces", "default,openshift", "comma-separated namespaces never mutated")
		excludePrefix  = flag.String("exclude-namespace-prefixes", "openshift-,kube-", "comma-separated namespace prefixes never mutated")
		logLevel       = flag.String("log-level", "info", "debug, info, warn or error")
	)
	flag.Parse()

	var level slog.Level
	if err := level.UnmarshalText([]byte(*logLevel)); err != nil {
		return err
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(log)

	store, err := rules.NewStore(*rulesFile, log)
	if err != nil {
		return err
	}
	log.Info("rules loaded", "path", *rulesFile, "rules", store.Get().Len())

	reloader, err := certs.NewReloader(*certFile, *keyFile)
	if err != nil {
		return err
	}

	excl := webhook.Exclusions{
		Names:    splitList(*excludeNames),
		Prefixes: splitList(*excludePrefix),
	}
	if *ownNamespace != "" {
		excl.Names = append(excl.Names, *ownNamespace)
	} else {
		log.Warn("webhook namespace unknown; set POD_NAMESPACE or -webhook-namespace so it is excluded")
	}

	mux := http.NewServeMux()
	mux.Handle("/mutate", &webhook.Handler{Rules: store, Exclusions: excl, Log: log})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })

	srv := &http.Server{
		Addr:              *addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		TLSConfig: &tls.Config{
			MinVersion:     tls.VersionTLS12,
			GetCertificate: reloader.GetCertificate,
		},
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go store.Watch(ctx, *reloadInterval)

	errCh := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", *addr, "excluded", excl)
		errCh <- srv.ListenAndServeTLS("", "")
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
