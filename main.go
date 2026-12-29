package main

import (
	"context"
	"embed"
	"errors"
	"log"
	"net/http"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/ad/domru/config"
	"github.com/ad/domru/handlers"
)

//go:embed templates/*
var templateFs embed.FS

func main() {
	if err := run(config.InitStore()); err != nil {
		log.Fatal(err)
	}
}

func newHTTPServer(port int, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              ":" + strconv.Itoa(port),
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}

func run(store *config.Store) error {
	h := handlers.NewHandlers(store, templateFs)

	startupCtx, cancelStartup := context.WithTimeout(context.Background(), 30*time.Second)
	h.RefreshAllAccounts(startupCtx)
	if err := h.Start(startupCtx); err != nil {
		log.Printf("runtime start warning: %v", err)
	}
	cancelStartup()

	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	port := store.Port()
	server := newHTTPServer(port, mux)

	sigCtx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()

	errCh := make(chan error, 1)
	go func() {
		log.Printf("start listening on :%d (%d accounts configured)", port, len(store.List()))
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	var serveErr error
	select {
	case serveErr = <-errCh:
	case <-sigCtx.Done():
		log.Println("shutdown signal received; stopping server and background managers")
	}

	// Close long-lived SSE/WebSocket subscriber streams first so http.Server.Shutdown
	// drains promptly, then give background managers their own fresh shutdown budget.
	h.CloseSubscribers()

	httpShutdownCtx, cancelHTTPShutdown := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelHTTPShutdown()
	if err := server.Shutdown(httpShutdownCtx); err != nil {
		log.Printf("http server shutdown: %v", err)
	}

	rtShutdownCtx, cancelRTShutdown := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelRTShutdown()
	if err := h.Shutdown(rtShutdownCtx); err != nil {
		log.Printf("runtime shutdown: %v", err)
	}
	return serveErr
}
