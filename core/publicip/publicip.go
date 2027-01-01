// Package publicip looks up the public IP observed from the caller's network
// vantage point through plain HTTPS echo services.
package publicip

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

// DefaultEndpoints are queried in order until one returns a well-formed address.
// The Cloudflare endpoint is last because its IP ranges are commonly filtered.
var DefaultEndpoints = []string{
	"https://api.ipify.org",
	"https://checkip.amazonaws.com",
	"https://ifconfig.me/ip",
	"https://icanhazip.com",
}

// maxResponseBytes bounds a response body; IPv4 and IPv6 text plus the usual
// trailing newline fit within 64 bytes.
const maxResponseBytes = 64

// maxAttemptTimeout bounds each endpoint attempt so one stalled endpoint does
// not consume the caller's whole observation budget.
const maxAttemptTimeout = 1500 * time.Millisecond

// Lookup GETs each endpoint in order and returns the first response body that
// trims to a single IPv4 or IPv6 address. Each attempt is capped at
// maxAttemptTimeout and at its share of the caller's remaining deadline. Every
// failure is joined so callers can report all of the endpoints they tried.
func Lookup(ctx context.Context, client *http.Client, endpoints []string) (string, error) {
	var failures []error
	deadline, hasDeadline := ctx.Deadline()
	for i, endpoint := range endpoints {
		if err := ctx.Err(); err != nil {
			if len(failures) == 0 || !errors.Is(failures[len(failures)-1], err) {
				failures = append(failures, fmt.Errorf("external IP lookup stopped: %w", err))
			}
			break
		}
		timeout := maxAttemptTimeout
		if hasDeadline {
			timeout = min(maxAttemptTimeout, time.Until(deadline)/time.Duration(len(endpoints)-i))
		}
		attemptCtx, cancel := context.WithTimeout(ctx, timeout)
		value, err := lookupEndpoint(attemptCtx, client, endpoint)
		cancel()
		if err == nil {
			return value, nil
		}
		failures = append(failures, err)
	}
	if len(failures) == 0 {
		return "", errors.New("external IP lookup has no endpoints")
	}
	return "", errors.Join(failures...)
}

func lookupEndpoint(ctx context.Context, client *http.Client, endpoint string) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return "", fmt.Errorf("create external IP request: %w", err)
	}
	response, err := client.Do(request)
	if err != nil {
		return "", fmt.Errorf("external IP request failed: %w", err)
	}
	body, readErr := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	closeErr := response.Body.Close()
	if closeErr != nil {
		return "", fmt.Errorf("close external IP response: %w", closeErr)
	}
	if readErr != nil {
		return "", fmt.Errorf("read external IP response: %w", readErr)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return "", fmt.Errorf("external IP response status=%d", response.StatusCode)
	}
	address, parseErr := netip.ParseAddr(strings.TrimSpace(string(body)))
	if len(body) <= maxResponseBytes && parseErr == nil && address.Zone() == "" {
		return address.String(), nil
	}
	return "", errors.New("external IP response is not a single IP address")
}
