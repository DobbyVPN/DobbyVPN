package common

// VPNDNSServers returns the resolver addresses installed for the VPN tunnel.
//
// Only IPv4: every profile carries IPv4 to these resolvers through the tunnel.
// macOS and Windows ask an IPv6 resolver first when one is listed, and a
// server without IPv6 silently drops those queries, so the first lookup after
// Connect waited seconds. AAAA records still resolve through these resolvers,
// and the tunnel keeps its IPv6 address and route.
func VPNDNSServers() []string {
	return []string{
		"9.9.9.9",
		"1.1.1.1",
	}
}
