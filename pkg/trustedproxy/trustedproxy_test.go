package trustedproxy

import (
	"math/rand"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
)

// A client can write any forwarded header; only a configured proxy's claim
// about the client may be believed, and an address the client prepended to the
// chain is never reached.
func TestForwardedClaimsAreBelievedOnlyFromTrustedProxies(t *testing.T) {
	set := Parse("10.0.0.0/8")
	request := func(remote, xff, host string) *http.Request {
		r := httptest.NewRequest("POST", "http://internal/x", nil)
		r.RemoteAddr = remote
		r.Header.Set("X-Forwarded-For", xff)
		r.Header.Set("X-Forwarded-Host", host)
		return r
	}
	if got := set.ClientIP(request("203.0.113.9:4000", "198.51.100.1", "evil.example")); got != "203.0.113.9" {
		t.Fatalf("direct client's own header was believed: %s", got)
	}
	if got := set.ClientIP(request("10.1.2.3:4000", "198.51.100.1, 203.0.113.50, 10.9.9.9", "")); got != "203.0.113.50" {
		t.Fatalf("client behind the proxy = %s, want the rightmost untrusted hop", got)
	}
	if _, host, ok := set.ForwardedOrigin(request("203.0.113.9:4000", "", "evil.example")); ok || host != "" {
		t.Fatalf("forwarded host from an untrusted peer was offered: %q", host)
	}
	if _, host, ok := set.ForwardedOrigin(request("10.1.2.3:4000", "", "app.example")); !ok || host != "app.example" {
		t.Fatalf("forwarded host from the trusted proxy = %q, %v", host, ok)
	}
}

// originalClientIP preserves the chain walk from 4a4dd16db1 as a differential oracle.
func originalClientIP(s Set, r *http.Request) string {
	if r == nil {
		return ""
	}
	peer, ok := peerAddr(r.RemoteAddr)
	if !ok {
		return strings.TrimSpace(r.RemoteAddr)
	}
	if !s.Contains(peer) {
		return peer.String()
	}
	chain := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(chain) - 1; i >= 0; i-- {
		hop, err := netip.ParseAddr(strings.TrimSpace(chain[i]))
		if err != nil {
			// A malformed hop ends the trustworthy part of the chain.
			return peer.String()
		}
		if !s.Contains(hop) {
			return hop.Unmap().String()
		}
	}
	return peer.String()
}

func TestClientIPDifferential(t *testing.T) {
	sets := []Set{Parse("none"), Parse(""), Parse("10.0.0.0/8, ::1/128"), Parse("private,loopback"), Parse("0.0.0.0/0, ::/0")}
	remotes := []string{"10.1.2.3:4000", "203.0.113.9:4000", "[::1]:4000", "[::ffff:10.1.2.3]:4000", "bad:remote:address", "", " 10.1.2.3 ", "[fe80::1%eth0]:4000"}
	headers := [][]string{nil, {}, {""}, {",,,"}, {"203.0.113.8"}, {"198.51.100.1, 203.0.113.50, 10.9.9.9"}, {"198.51.100.1", "10.9.9.9"}, {"", "203.0.113.9"}, {"203.0.113.9", ""}, {"10.1.1.1", "", "10.2.2.2"}, {"garbage,203.0.113.9"}, {"203.0.113.9,garbage"}, {"203.0.113.9,,10.1.1.1"}, {"203.0.113.9;10.1.1.1"}, {"::ffff:203.0.113.9", "::1"}, {"fe80::1%eth0, ::1"}, {"\u2003203.0.113.9\u00a0,\t10.1.1.1\r\n"}, {"２０３.0.113.9"}, {"203.0.113.9\x00"}, {string([]byte{0xff, ',', 'x'})}}
	checks := 0
	check := func(s Set, r *http.Request) {
		t.Helper()
		want, got := originalClientIP(s, r), s.ClientIP(r)
		if got != want {
			t.Fatalf("remote=%q headers=%q: got %q want %q", r.RemoteAddr, r.Header, got, want)
		}
		if again := s.ClientIP(r); again != got {
			t.Fatalf("nondeterministic result: %q, %q", got, again)
		}
		checks++
	}
	for _, s := range sets {
		if got := s.ClientIP(nil); got != originalClientIP(s, nil) {
			t.Fatalf("nil request: %q", got)
		}
		for _, remote := range remotes {
			for _, values := range headers {
				check(s, &http.Request{RemoteAddr: remote, Header: http.Header{"X-Forwarded-For": values}})
			}
		}
	}
	rng := rand.New(rand.NewSource(20261205))
	tokens := []string{"", " ", "10.1.1.1", "203.0.113.9", "::1", "::ffff:10.2.3.4", "fe80::1%eth0", "bad", "[::1]", "203.0.113.9:80", "\u2003", "\xff", "\x00", "１０.1.1.1", "10.1.1.1,203.0.113.9"}
	for n := 0; n < 10000; n++ {
		var values []string
		for h := rng.Intn(6); h > 0; h-- {
			parts := make([]string, rng.Intn(12))
			for i := range parts {
				parts[i] = tokens[rng.Intn(len(tokens))]
			}
			values = append(values, strings.Join(parts, ","))
		}
		check(sets[rng.Intn(len(sets))], &http.Request{RemoteAddr: remotes[rng.Intn(len(remotes))], Header: http.Header{"X-Forwarded-For": values}})
	}
	t.Logf("%d differential inputs plus nil requests; repeated results identical", checks)
}

func TestClientIPConcurrentReaders(t *testing.T) {
	s := Parse("10.0.0.0/8,::1/128")
	requests := []*http.Request{
		{RemoteAddr: "10.1.1.1:80", Header: http.Header{"X-Forwarded-For": {"203.0.113.9", "10.2.2.2, ::1"}}},
		{RemoteAddr: "[::1]:80", Header: http.Header{"X-Forwarded-For": {"203.0.113.9,invalid,10.2.2.2"}}},
		{RemoteAddr: "203.0.113.9:80", Header: http.Header{"X-Forwarded-For": {"198.51.100.1"}}},
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Go(func() {
			for j := 0; j < 1024; j++ {
				for _, r := range requests {
					if got, want := s.ClientIP(r), originalClientIP(s, r); got != want {
						t.Errorf("concurrent result %q want %q", got, want)
						return
					}
				}
			}
		})
	}
	wg.Wait()
	t.Log("24576 concurrent differential reads")
}
