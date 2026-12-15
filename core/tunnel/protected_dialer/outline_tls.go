package protected_dialer

import (
	"context"

	"golang.getoutline.org/sdk/transport"
	"golang.getoutline.org/sdk/x/configurl"

	"core/log"
)

// Only the SDK's standard-verifying TLS parser grants this marker. Its dialer
// completes certificate verification before returning each connection, including
// when VerifyConnection leaves crypto/tls.ConnectionState.VerifiedChains empty.
type outlineVerifiedTLSStreamDialer struct {
	transport.StreamDialer
}

func registerOutlineVerifiedTLS(registry configurl.MutableRegistry) {
	parseTLS, lookupErr := configurl.Lookup[transport.StreamDialer](registry, "tls")
	configurl.Register(registry, "tls", func(ctx context.Context, r configurl.Registry, config *configurl.Config) (transport.StreamDialer, error) {
		if lookupErr != nil {
			return nil, lookupErr
		}
		dialer, err := parseTLS(ctx, r, config)
		if err != nil {
			return nil, err
		}
		return outlineVerifiedTLSStreamDialer{dialer}, nil
	})
}

// Call only after the WebSocket upgrade on this dialer's connection succeeds.
func recordOutlineWSSConnection(stream transport.StreamDialer) {
	if _, verified := stream.(outlineVerifiedTLSStreamDialer); verified {
		log.Info(Category, "Outline WSS connected", nil)
	}
}
