package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"strings"
)

const (
	// DefaultSupervisorBaseURL is the Home Assistant Supervisor API host inside
	// an add-on container.
	DefaultSupervisorBaseURL = "http://supervisor"

	// HAEventPath is the Home Assistant Core Event API endpoint for doorbell events.
	HAEventPath = "/core/api/events/domru_doorbell_call"

	// SignatureHeader is the HTTP header carrying the optional webhook HMAC-SHA256
	// signature in the format "sha256=<hex>".
	SignatureHeader = "X-Domru-Signature"

	redactedPlaceholder = "***"
	maxDrainBytes       = 4096
)

type haDeliveryJob struct {
	endpoint string
	token    string
	payload  []byte
}

type webhookDeliveryJob struct {
	targetURL string
	secret    string
	payload   []byte
}

// ComputeSignature computes the X-Domru-Signature header value ("sha256=<hex>")
// for payload signed with secret using HMAC-SHA256.
func ComputeSignature(secret string, payload []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(payload)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// VerifySignature checks whether signatureHeader matches the expected
// HMAC-SHA256 signature of payload under secret using constant-time comparison.
func VerifySignature(secret string, payload []byte, signatureHeader string) bool {
	if secret == "" || !strings.HasPrefix(signatureHeader, "sha256=") {
		return false
	}
	expected := ComputeSignature(secret, payload)
	return hmac.Equal([]byte(expected), []byte(signatureHeader))
}

func (h *EventHub) runHAWorker() {
	defer h.wg.Done()
	for job := range h.haCh {
		h.deliverHA(job)
	}
}

func (h *EventHub) runWebhookWorker() {
	defer h.wg.Done()
	for job := range h.webhookCh {
		h.deliverWebhook(job)
	}
}

func (h *EventHub) deliverHA(job haDeliveryJob) {
	ctx, cancel := context.WithTimeout(h.ctx, h.deliveryTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, job.endpoint, bytes.NewReader(job.payload))
	if err != nil {
		h.logf("notify: failed to build HA event request (%s): %s", redactURL(job.endpoint), redactSecrets(err.Error(), job.token))
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+job.token)

	resp, err := h.httpClient.Do(req)
	if err != nil {
		h.logf("notify: HA event delivery failed (%s): %s", redactURL(job.endpoint), redactSecrets(err.Error(), job.token))
		return
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		h.logf("notify: HA event delivery returned HTTP %d (%s)", resp.StatusCode, redactURL(job.endpoint))
	}
}

func (h *EventHub) deliverWebhook(job webhookDeliveryJob) {
	ctx, cancel := context.WithTimeout(h.ctx, h.deliveryTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, job.targetURL, bytes.NewReader(job.payload))
	if err != nil {
		h.logf("notify: failed to build webhook request (%s): %s", redactURL(job.targetURL), redactSecrets(err.Error(), job.secret))
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if job.secret != "" {
		req.Header.Set(SignatureHeader, ComputeSignature(job.secret, job.payload))
	}

	resp, err := h.httpClient.Do(req)
	if err != nil {
		h.logf("notify: webhook delivery failed (%s): %s", redactURL(job.targetURL), redactSecrets(err.Error(), job.secret))
		return
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		h.logf("notify: webhook delivery returned HTTP %d (%s)", resp.StatusCode, redactURL(job.targetURL))
	}
}

// redactURL removes userinfo, query parameters, and fragments from a URL before
// writing it to logs so embedded tokens or basic-auth credentials never leak.
func redactURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return redactedPlaceholder
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

// redactSecrets masks any occurrence of the provided secret strings and any
// inline URL credentials/queries within an error string.
func redactSecrets(msg string, secrets ...string) string {
	out := msg
	for _, s := range secrets {
		if s != "" {
			out = strings.ReplaceAll(out, s, redactedPlaceholder)
		}
	}
	// Scrub any embedded URL userinfo or query string that net/http may include
	// in *url.Error strings.
	for _, field := range strings.Fields(out) {
		trimmed := strings.Trim(field, `"'(),;`)
		if strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "https://") {
			u, err := url.Parse(trimmed)
			if err == nil && (u.User != nil || u.RawQuery != "" || u.Fragment != "") {
				out = strings.ReplaceAll(out, trimmed, redactURL(trimmed))
			}
		}
	}
	return out
}
