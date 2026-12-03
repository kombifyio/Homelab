package relocation

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"
)

func TestPublicRelocationAdmission(t *testing.T) {
	if err := RequireApproval(t.Context(), true); !errors.Is(err, ErrPublicApprovalRequired) {
		t.Fatalf("unapproved public move admitted: %v", err)
	}
	if err := RequireApproval(t.Context(), false); err != nil {
		t.Fatalf("private move required approval: %v", err)
	}
	if err := RequireApproval(WithGatewayApproval(t.Context()), true); err != nil {
		t.Fatalf("Gateway-approved public move refused: %v", err)
	}
	if err := RequireApproval(t.Context(), true); !errors.Is(err, ErrPublicApprovalRequired) {
		t.Fatalf("approval leaked to another call: %v", err)
	}
}

func TestPublicationApproval(t *testing.T) {
	public := netip.MustParseAddr("11.22.33.44")
	for _, tc := range []struct {
		name       string
		switches   []string
		reachable  bool
		answers    []string
		lookupErr  error
		want       bool
		wantErr    bool
		wantLookup bool
	}{
		{name: "custom public name", switches: []string{"old.test=app.customer.com"}, reachable: true, answers: []string{public.String()}, want: true, wantLookup: true},
		{name: "sslip public name", switches: []string{"old.test=app.11.22.33.44.sslip.io"}, reachable: true, answers: []string{public.String()}, want: true, wantLookup: true},
		{name: "nip public name", switches: []string{"old.test=app.11.22.33.44.nip.io"}, reachable: true, answers: []string{public.String()}, want: true, wantLookup: true},
		{name: "private LAN wildcard", switches: []string{"old.test=app.192.168.1.42.nip.io"}},
		{name: "private LAN sslip", switches: []string{"old.test=app.10.0.0.5.sslip.io"}},
		{name: "custom name on private server", switches: []string{"old.test=app.customer.com"}},
		{name: "no switch", reachable: true},
		{name: "reserved names", switches: []string{"old.test=new.test", "old.test=new.example", "old.test=new.invalid", "old.test=LOCALHOST."}, reachable: true},
		{name: "private DNS on public server", switches: []string{"old.test=app.172.16.0.5.sslip.io"}, reachable: true, answers: []string{"172.16.0.5"}, wantLookup: true},
		{name: "another server", switches: []string{"old.test=app.customer.com"}, reachable: true, answers: []string{"11.22.33.45"}, wantLookup: true},
		{name: "mapped IPv4 answer", switches: []string{"old.test=app.customer.com"}, reachable: true, answers: []string{"::ffff:11.22.33.44"}, want: true, wantLookup: true},
		{name: "mixed public and private answers", switches: []string{"old.test=app.customer.com"}, reachable: true, answers: []string{"192.168.1.42", public.String()}, want: true, wantLookup: true},
		{name: "missing DNS name", switches: []string{"old.test=app.customer.com"}, reachable: true, lookupErr: &net.DNSError{IsNotFound: true}, wantLookup: true},
		{name: "DNS outage fails closed", switches: []string{"old.test=app.customer.com"}, reachable: true, lookupErr: &net.DNSError{IsTimeout: true}, wantErr: true, wantLookup: true},
		{name: "malformed switch fails closed", switches: []string{"old.test=https://customer.com"}, reachable: true, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hosts, err := PublicHosts(tc.switches)
			addresses := map[netip.Addr]struct{}{}
			if tc.reachable {
				addresses[public] = struct{}{}
			}
			called := false
			publishes := false
			if err == nil {
				publishes, err = Publishes(t.Context(), hosts, addresses, func(_ context.Context, network, host string) ([]netip.Addr, error) {
					called = true
					if network != "ip" || host[len(host)-1] != '.' {
						t.Fatalf("DNS lookup must use absolute A/AAAA names: %s %s", network, host)
					}
					var answers []netip.Addr
					for _, answer := range tc.answers {
						answers = append(answers, netip.MustParseAddr(answer))
					}
					return answers, tc.lookupErr
				})
			}
			if publishes != tc.want || (err != nil) != tc.wantErr || called != tc.wantLookup {
				t.Fatalf("publishes=%v error=%v DNS=%v; want publishes=%v error=%v DNS=%v", publishes, err, called, tc.want, tc.wantErr, tc.wantLookup)
			}
		})
	}
}

func TestPublicationChecksEveryDomainAndIPv6(t *testing.T) {
	hosts, err := PublicHosts([]string{"old.test=private.customer.com", "old.test=public.customer.com."})
	if err != nil {
		t.Fatal(err)
	}
	public := netip.MustParseAddr("2606:4700::1111")
	publishes, err := Publishes(t.Context(), hosts, map[netip.Addr]struct{}{public: {}}, func(_ context.Context, _, host string) ([]netip.Addr, error) {
		switch host {
		case "private.customer.com.":
			return []netip.Addr{netip.MustParseAddr("fd00::1")}, nil
		case "public.customer.com.":
			return []netip.Addr{public}, nil
		default:
			return nil, errors.New("unexpected host")
		}
	})
	if !publishes || err != nil {
		t.Fatalf("second domain publishes over IPv6: got %v, %v", publishes, err)
	}
}
