package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"time"
)

const (
	turnstileOrigin           = "https://challenges.cloudflare.com"
	turnstileVerifyURL        = turnstileOrigin + "/turnstile/v0/siteverify"
	turnstileAction           = "login"
	turnstileTimeout          = 10 * time.Second
	maxTurnstileTokenLength   = 2048
	maxTurnstileResponseBytes = 16 * 1024
)

// TurnstileVerifier checks login widget tokens with Cloudflare.
type TurnstileVerifier struct {
	secret    string
	hostnames []string
	verifyURL string
	client    *http.Client
}

// NewTurnstileVerifier accepts tokens issued for the given hostnames.
func NewTurnstileVerifier(secret string, hostnames []string) *TurnstileVerifier {
	return &TurnstileVerifier{
		secret:    secret,
		hostnames: hostnames,
		verifyURL: turnstileVerifyURL,
		client:    &http.Client{Timeout: turnstileTimeout},
	}
}

// Verify reports whether Cloudflare accepts the token for the login action and
// an allowed hostname. Any error counts as a rejection.
func (verifier *TurnstileVerifier) Verify(token string, clientIP string) bool {
	if token == "" || len(token) > maxTurnstileTokenLength {
		return false
	}
	response, err := verifier.client.PostForm(verifier.verifyURL, url.Values{
		"secret":   {verifier.secret},
		"response": {token},
		"remoteip": {clientIP},
	})
	if err != nil {
		slog.Warn("turnstile_unreachable", "error", err)
		return false
	}
	defer response.Body.Close()

	var result struct {
		Success    bool     `json:"success"`
		ErrorCodes []string `json:"error-codes"`
		Action     string   `json:"action"`
		Hostname   string   `json:"hostname"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, maxTurnstileResponseBytes)).Decode(&result); err != nil {
		slog.Warn("turnstile_bad_response", "status", response.StatusCode, "error", err)
		return false
	}
	if response.StatusCode != http.StatusOK || !result.Success {
		slog.Warn("turnstile_rejected", "status", response.StatusCode, "codes", result.ErrorCodes)
		return false
	}
	if result.Action != turnstileAction || !slices.Contains(verifier.hostnames, result.Hostname) {
		slog.Warn("turnstile_mismatch", "action", result.Action, "hostname", result.Hostname)
		return false
	}
	return true
}
