package tunnel

import (
	"net"
	"net/url"
	"strings"
)

// ConnectCommand carries the resolved control-plane origin, never the pairing.
// It is empty when a server could not connect to that origin with a verified
// certificate. An HTTPS address in the home network counts when the operator
// configured it; the private-LAN bridge has a self-signed key and keeps its
// pinned installer instead (callers check LocalBridgePin first).
func ConnectCommand(origin string) string {
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
		return ""
	}
	ip := net.ParseIP(parsed.Hostname())
	loopback := strings.EqualFold(parsed.Hostname(), "localhost") || (ip != nil && ip.IsLoopback())
	if parsed.Scheme != "https" && (parsed.Scheme != "http" || !loopback) {
		return ""
	}
	if ip != nil && ip.IsLinkLocalUnicast() {
		return ""
	}
	return "sudo stackkit connect --server " + shQuote(parsed.Scheme+"://"+parsed.Host)
}
