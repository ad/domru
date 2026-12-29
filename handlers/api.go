package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
)

// HANetwork queries the Home Assistant supervisor for the host IPv4 address.
func (h *Handler) HANetwork() (string, error) {
	supervisorToken, ok := os.LookupEnv("SUPERVISOR_TOKEN")
	if !ok || supervisorToken == "" {
		return "", fmt.Errorf("supervisor token not set")
	}

	ctx, cancel := context.WithTimeout(context.Background(), defaultRequestTimeout)
	defer cancel()

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, h.haNetURL, nil)
	if err != nil {
		return "", err
	}

	request.Header.Set("Content-Type", "application/json; charset=UTF-8")
	request.Header.Set("Authorization", "Bearer "+supervisorToken)

	resp, err := h.httpClient.Do(request)
	if err != nil {
		return "", fmt.Errorf("supervisor ip request: %w", err)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			log.Printf("close supervisor response body: %v", closeErr)
		}
	}()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("supervisor ip ReadAll: %w", err)
	}

	var haconfig HAConfig
	if err := json.Unmarshal(body, &haconfig); err != nil {
		return "", fmt.Errorf("supervisor ip Unmarshal: %w", err)
	}

	if haconfig.Result == "ok" && len(haconfig.Data.Interfaces) > 0 && len(haconfig.Data.Interfaces[0].Ipv4.Address) > 0 {
		address := strings.Split(haconfig.Data.Interfaces[0].Ipv4.Address[0], "/")
		return address[0], nil
	}

	return "", fmt.Errorf("supervisor ip not found")
}
