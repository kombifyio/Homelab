// Package relocation classifies the public-disclosure approval case for a move.
package relocation

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

var ErrPublicApprovalRequired = errors.New("relocation_public_approval_required")

type gatewayApprovalKey struct{}

// WithGatewayApproval is used only after the signed Gateway approved-call
// route has verified the full request body and idempotency key.
func WithGatewayApproval(ctx context.Context) context.Context {
	return context.WithValue(ctx, gatewayApprovalKey{}, true)
}

// RequireApproval enforces publication admission on agent calls. The exposure
// fact comes from authorized server state, and the approval from the trusted
// route's context; neither is accepted from a relocation request.
func RequireApproval(ctx context.Context, publishes bool) error {
	approved, _ := ctx.Value(gatewayApprovalKey{}).(bool)
	if publishes && !approved {
		return ErrPublicApprovalRequired
	}
	return nil
}

// PublicHosts returns potential public destinations, including custom domains
// and wildcard-IP services. RFC 2606 reserved names cannot publish a resource.
func PublicHosts(switches []string) ([]string, error) {
	if len(switches) > 64 {
		return nil, fmt.Errorf("too many relocation domain switches")
	}
	hosts := make([]string, 0, len(switches))
	for _, value := range switches {
		_, target, err := stackkitcommand.ParseRelocationDomainSwitch(value)
		if err != nil {
			return nil, err
		}
		target = strings.TrimSuffix(target, ".")
		reserved := false
		for _, suffix := range []string{"test", "example", "invalid", "localhost"} {
			if target == suffix || strings.HasSuffix(target, "."+suffix) {
				reserved = true
				break
			}
		}
		if !reserved {
			hosts = append(hosts, target)
		}
	}
	return hosts, nil
}

// Publishes matches public DNS answers against the destination's authorized
// public addresses. The caller derives those addresses from admitted server
// observations, never tool arguments. Private-only destinations need no DNS
// lookup: a publicly resolvable name alone does not make them public.
func Publishes(ctx context.Context, hosts []string, publicAddresses map[netip.Addr]struct{}, lookup func(context.Context, string, string) ([]netip.Addr, error)) (bool, error) {
	if len(publicAddresses) == 0 || len(hosts) == 0 {
		return false, nil
	}
	dnsContext, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for _, name := range hosts {
		addresses, err := lookup(dnsContext, "ip", name+".")
		if err != nil {
			var dnsErr *net.DNSError
			if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
				continue
			}
			return false, fmt.Errorf("relocation domain resolution unavailable: %w", err)
		}
		for _, address := range addresses {
			if _, matches := publicAddresses[address.Unmap()]; matches {
				return true, nil
			}
		}
	}
	return false, nil
}
