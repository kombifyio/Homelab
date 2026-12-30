package homeassistant

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"

	"github.com/kombifyio/homelab/pkg/ril/workflow"
	"github.com/kombifyio/homelab/pkg/ril/workflows"
)

// sourceAdapterField names the guest a move's copy was made on.
const sourceAdapterField = "source_adapter"

var (
	errOtherSource   = errors.New("the archived Home Assistant does not run on the guest this move may stop")
	errUnnamedSource = errors.New("the copy does not name the guest it was made on; this move may neither stop nor start a system")
)

// separateTarget proves that a restore writes to the approved target and never
// back into the original. The isolation of the reserved guest says nothing about
// that: the copy goes to the Supervisor address, which is configured apart from
// the guest. Every client keeps its address, so the one compared here is the one
// written to. No grant allows a restore in place, and neither does a move. This
// only refuses early: one system can have several addresses, so reservedTarget
// decides before a write. An original without a known address may be gone for
// good and does not keep its copy from the reserved guest.
func (b *MigrationBinding) separateTarget(ctx context.Context, originals ...*Client) error {
	core, err := b.TargetCore.pinnedAddress(ctx)
	if err != nil {
		return err
	}
	written, err := b.TargetSupervisor.client.pinnedAddress(ctx)
	if err != nil {
		return err
	}
	// Through Core the Supervisor has no address of its own.
	if written.Addr() != core.Addr() || (b.TargetSupervisor.viaCore && written != core) {
		return refuse("recovery_target_differs")
	}
	originals = append(originals, b.SourceCore)
	switch source := b.sourceBackup().(type) {
	case *Supervisor:
		originals = append(originals, source.client)
	case *CoreBackup:
		originals = append(originals, source.Client)
	}
	for _, original := range originals {
		if original == nil {
			continue
		}
		used, err := original.pinnedAddress(ctx)
		if err != nil {
			continue
		}
		if sameSystem(used, core) || sameSystem(used, written) {
			return refuse("recovery_target_is_source")
		}
	}
	return nil
}

// reservedTarget proves that this Supervisor runs on the reserved guest: it has
// the management adapter Proxmox made for that guest. The original is not asked,
// so it may be off, restart or answer under any other address. Accounts and the
// installation come along with a restore and prove nothing here.
func (b *MigrationBinding) reservedTarget(ctx context.Context, answering *Supervisor) error {
	adapter, err := b.Runtime.TargetAdapter(ctx)
	if err != nil {
		return err
	}
	reserved, err := answering.hasAdapter(ctx, adapter)
	if err != nil {
		return err
	}
	if !reserved {
		return refuse("recovery_target_differs")
	}
	return nil
}

// sourceGuest proves that the Supervisor whose copy is made runs on the guest the
// move will stop, and answers the adapter that shows it. Both are configured apart
// from each other: otherwise one home could be copied and another switched off.
func (b *MigrationBinding) sourceGuest(ctx context.Context, answering *Supervisor) (string, error) {
	adapters, err := b.Runtime.SourceAdapters(ctx)
	if err != nil {
		return "", err
	}
	for _, adapter := range adapters {
		if found, err := answering.hasAdapter(ctx, adapter); err != nil {
			return "", err
		} else if found {
			return adapter, nil
		}
	}
	return "", errOtherSource
}

// ofArchivedSource goes on only while the original is still the guest the copy was
// made on. The configuration can change while a move waits or before its return.
// Only its host is asked, so the original may be off. A Supervisor source always
// needs the guest named by its copy, however old the copy is; only a container
// has none.
func (b *MigrationBinding) ofArchivedSource(next workflow.ActivityFunc) workflow.ActivityFunc {
	return func(ctx context.Context, input map[string]any) (map[string]any, error) {
		if err := b.authorize(input); err != nil {
			return nil, err
		}
		evidence, _ := input["evidence"].(map[string]any)
		copied, _ := evidence[workflows.ActHASourceArchive].(map[string]any)
		made := str(copied, sourceAdapterField)
		if _, container := b.sourceBackup().(*CoreBackup); made == "" && !container {
			return nil, errUnnamedSource
		}
		if made != "" {
			adapters, err := b.Runtime.SourceAdapters(ctx)
			if err != nil {
				return nil, err
			}
			if !slices.Contains(adapters, made) {
				return nil, errOtherSource
			}
		}
		return next(ctx, input)
	}
}

// sameSystem treats every port of one address as the same system. Only this
// machine's own address can lead to different ones, for example through tunnels.
func sameSystem(a, b netip.AddrPort) bool {
	return a == b || a.Addr() == b.Addr() && !a.Addr().IsLoopback()
}

// pinnedAddress is where every request of this client goes, whatever it is named.
func (c *Client) pinnedAddress(ctx context.Context) (netip.AddrPort, error) {
	address, err := c.address(ctx)
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("%w: its address is not known", ErrUnavailable)
	}
	pinned, err := netip.ParseAddrPort(address)
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("%w: its address is not known", ErrUnavailable)
	}
	return netip.AddrPortFrom(pinned.Addr().Unmap(), pinned.Port()), nil
}
