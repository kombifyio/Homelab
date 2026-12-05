package observability

// Scrubbing shared by the Sentry wiring (observability.go) and the logger
// (logging.go). It has no Sentry dependency, so it is also part of the Full
// Local build (build tag kombify_full_local).

import (
	"bytes"
	"net/url"
	"strings"
)

var sensitiveMetadataTokens = [...][]byte{
	[]byte("authorization"),
	[]byte("cookie"),
	[]byte("password"),
	[]byte("secret"),
	[]byte("token"),
	[]byte("signature"),
	[]byte("query"),
	[]byte("body"),
	[]byte("email"),
	[]byte("ipaddress"),
	[]byte("requestdata"),
	[]byte("env"),
	[]byte("xkombify"),
	[]byte("xuser"),
	[]byte("xorg"),
}

func hasHTTPPrefix(s string) bool {
	if len(s) < 5 {
		return false
	}
	if (s[0]|0x20) != 'h' || (s[1]|0x20) != 't' || (s[2]|0x20) != 't' || (s[3]|0x20) != 'p' {
		return false
	}
	if s[4] == ':' {
		return true
	}
	return len(s) >= 6 && (s[4]|0x20) == 's' && s[5] == ':'
}

func scrubURL(value string) string {
	if !hasHTTPPrefix(value) {
		return value
	}
	parsed, err := url.Parse(value)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return value
	}
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.ForceQuery = false
	parsed.Fragment = ""
	return parsed.String()
}

func sensitiveMetadataKey(key string) bool {
	var stackBuf [64]byte
	var buf []byte
	if len(key) <= len(stackBuf) {
		buf = stackBuf[:0]
	} else {
		buf = make([]byte, 0, len(key))
	}
	ascii := true
	for i := 0; i < len(key); i++ {
		c := key[i]
		if c >= 0x80 {
			ascii = false
			break
		}
		if c == '-' || c == '_' || c == '.' {
			continue
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		buf = append(buf, c)
	}
	if !ascii {
		lower := strings.ToLower(key)
		buf = make([]byte, 0, len(lower))
		for i := 0; i < len(lower); i++ {
			c := lower[i]
			if c == '-' || c == '_' || c == '.' {
				continue
			}
			buf = append(buf, c)
		}
	}
	for _, sensitive := range sensitiveMetadataTokens {
		if bytes.Contains(buf, sensitive) {
			return true
		}
	}
	return false
}
