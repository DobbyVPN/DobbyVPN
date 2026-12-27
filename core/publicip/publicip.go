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
var DefaultEndpoints = []string{
	"https://api.ipify.org",
	"https://checkip.amazonaws.com",
	"https://ifconfig.me/ip",
	"https://icanhazip.com",
}

const (
	// maxResponseBytes bounds a response body; IPv4 and IPv6 text plus the usual
	// trailing newline fit within 64 bytes.
	maxResponseBytes = 64
	// maxEndpointTimeout bounds non-final attempts while reserving part of the
	// caller's remaining deadline for endpoints not yet tried.
	maxEndpointTimeout = time.Second
)

// Lookup GETs each endpoint in order and returns the first response body that
// trims to a single IPv4 or IPv6 address. Every failure is joined so callers
// can report all of the endpoints they tried.
func Lookup(ctx context.Context, client *http.Client, endpoints []string) (string, error) {
	var failures []error
	for index, endpoint := range endpoints {
		if err := ctx.Err(); err != nil {
			failures = append(failures, err)
			break
		}
		var attemptCtx context.Context
		var cancel context.CancelFunc
		if index == len(endpoints)-1 {
			attemptCtx, cancel = context.WithCancel(ctx)
		} else {
			timeout := maxEndpointTimeout
			if deadline, ok := ctx.Deadline(); ok {
				remainingEndpoints := len(endpoints) - index
				if share := time.Until(deadline) / time.Duration(remainingEndpoints); share < timeout {
					timeout = share
				}
			}
			attemptCtx, cancel = context.WithTimeout(ctx, timeout)
		}
		value, err := lookupEndpoint(attemptCtx, client, endpoint)
		cancel()
		if err != nil {
			failures = append(failures, err)
			if ctxErr := ctx.Err(); ctxErr != nil {
				failures = append(failures, ctxErr)
				break
			}
			continue
		}
		return value, nil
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
