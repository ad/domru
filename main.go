package main

import (
	"context"
	"embed"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/ad/domru/config"
	"github.com/ad/domru/handlers"
)

//go:embed templates/*
var templateFs embed.FS

func main() {
	store := config.InitStore()
	h := handlers.NewHandlers(store, templateFs)

	h.RefreshAllAccounts(context.Background())

	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	port := store.Port()
	server := &http.Server{
		Addr:              ":" + strconv.Itoa(port),
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	log.Printf("start listening on :%d (%d accounts configured)", port, len(store.List()))

	if err := server.ListenAndServe(); err != nil {
		log.Fatalf("ListenAndServe: %v", err)
	}
}
