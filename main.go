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
	store := config.InitStore()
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
	server := &http.Server{
		Addr:              ":" + strconv.Itoa(port),
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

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

	select {
	case err, ok := <-errCh:
		if ok && err != nil {
			log.Printf("ListenAndServe: %v", err)
		}
	case <-sigCtx.Done():
		log.Println("shutdown signal received; stopping server and background managers")
	}

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelShutdown()

	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Printf("http server shutdown: %v", err)
	}
	if err := h.Shutdown(shutdownCtx); err != nil {
		log.Printf("runtime shutdown: %v", err)
	}
}
