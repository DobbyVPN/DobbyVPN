package mieru

import (
	"strings"

	mierudbby "github.com/DobbyVPN/mieru-dbby"

	"core/protocol"
)

// NewClientConfig converts the immutable accepted profile into attempt-owned settings.
func NewClientConfig(accepted protocol.MieruConfig) (mierudbby.ClientConfig, error) {
	config := mierudbby.ClientConfig{
		Username: accepted.Username,
		Password: accepted.Password,
		Servers: []mierudbby.Endpoint{{
			Host: accepted.Server,
			Ports: []mierudbby.PortSpec{{
				Port:    int(accepted.Port),
				Network: strings.ToLower(accepted.Transport),
			}},
		}},
		UnsafeLegacyUDP: false,
		Limits:          mierudbby.Limits{MaxSessions: 1024},
	}
	if err := mierudbby.ValidateClientConfig(config); err != nil {
		return mierudbby.ClientConfig{}, err
	}
	return config, nil
}
