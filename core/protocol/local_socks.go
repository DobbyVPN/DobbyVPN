package protocol

import "net/url"

// LocalSOCKSAddr formats the authenticated local SOCKS endpoint consumed by
// tunnel.Engine.Attach. Credentials are escaped with url.UserPassword so a
// reserved character in a generated password cannot change how the endpoint
// is parsed.
func LocalSOCKSAddr(user, pass, hostPort string) string {
	return url.UserPassword(user, pass).String() + "@" + hostPort
}
