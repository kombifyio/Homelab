package jobs

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// TransferRelaySlot is one ciphertext relay slot of a native application
// transfer between nodes that cannot reach each other directly.
type TransferRelaySlot struct {
	// SlotID names a presigned relay slot to its relay.
	SlotID string
	// TransferID and ArchiveSHA256 name an in-process relay slot.
	TransferID    string
	ArchiveSHA256 string
	UploadURL     string
	DownloadURL   string
	// UploadToken and DownloadToken are the in-process relay's bearer
	// capabilities; a presigned slot has none.
	UploadToken   string
	DownloadToken string
	// Presigned marks URLs that carry their own authorization (SigV4 query).
	Presigned bool
	// MaxBytes is the largest archive a presigned slot carries.
	MaxBytes  int64
	ExpiresAt time.Time
}

// TransferRelay stages opaque age-encrypted transfer archives when source and
// destination cannot reach each other directly over TCP.
type TransferRelay interface {
	BaseURL() string
	// Presigned reports a relay that mints its slot without the archive
	// digest, so the move mints it before the source stops.
	Presigned() bool
	AllocateSlot(transferID, archiveSHA256 string, ttl time.Duration, maxBytes int64) (TransferRelaySlot, error)
	ReleaseSlot(slot TransferRelaySlot)
}

// Presigned relay windows. The upload runs to completion first; the download
// starts only after it succeeded, so no Guard ever sits in a long copy command
// while the other side of the same move has to stop or resume. Each command
// budget fits stackkitcommand.MaxCommandTimeout, which every transport and
// every Guard enforces. A presigned slot lives from just before the export
// until the download budget ends. The in-process bearer-token relay keeps
// stackKitRelocationTransferTimeout and its concurrent copy.
const (
	presignedPushBudget  = stackkitcommand.MaxCommandTimeout
	presignedFetchBudget = stackkitcommand.ApplicationTransferPresignedFetchWait + stackkitcommand.ApplicationTransferFetchBodyAllowance + 5*time.Minute
	// RelaySlotTTL covers the export, the upload and the download budgets
	// inside the Gateway's longest slot lifetime: 12 + 120 + 95 + 10 = 237 min.
	RelaySlotTTL = stackKitRelocationTransferTimeout + presignedPushBudget + presignedFetchBudget + 10*time.Minute
	// gatewayRelayMaxSlotTTL is the longest presigned URL lifetime the
	// Gateway mints (TRANSFER_RELAY_MAX_TTL_SECONDS).
	gatewayRelayMaxSlotTTL = 4 * time.Hour
)

// The CLI ends the upload and the download before the Guard's command timeout
// does, both budgets fit the command cap every Guard admits, and the slot is
// minted inside the Gateway's longest URL lifetime.
const (
	_ = uint64(presignedPushBudget - stackkitcommand.ApplicationTransferPresignedPushTTL - 5*time.Minute)
	_ = uint64(presignedFetchBudget - stackkitcommand.ApplicationTransferPresignedFetchWait - stackkitcommand.ApplicationTransferFetchBodyAllowance - 5*time.Minute)
	_ = uint64(stackkitcommand.MaxCommandTimeout - presignedPushBudget)
	_ = uint64(stackkitcommand.MaxCommandTimeout - presignedFetchBudget)
	_ = uint64(gatewayRelayMaxSlotTTL - RelaySlotTTL)
)

// relayCopyBudget is the command budget of one presigned relay copy step. A
// copy step only moves ciphertext the export already sealed. Its command
// authority admits the start (a terminal report whose effect began inside the
// window is accepted, guardbinding.AcceptRevision), and this budget, sent to
// the Guard as the command timeout, bounds the run on both sides. Every other
// transfer step, the in-process relay's included, keeps
// stackKitRelocationTransferTimeout inside the authority window.
func relayCopyBudget(command *agentpb.StackKitCommand) time.Duration {
	if command.GetOperation() != agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_TRANSFER {
		return 0
	}
	request, err := stackkitcommand.DecodeApplicationTransferRequest(command.ApplicationTransferJson)
	if err != nil || !request.PresignedRelay {
		return 0
	}
	switch request.Step {
	case stackkitcommand.TransferStepPush:
		return presignedPushBudget
	case stackkitcommand.TransferStepFetch:
		return presignedFetchBudget
	default:
		return 0
	}
}

// transferArchiveUpperBound bounds the encrypted archive from the signed export
// manifest: the uncompressed archived bytes, one tar header and padding per
// entry, the manifest and runbook members, and gzip and age framing (below
// 0.1 %). The manifest names no compressed size, so a compressible export can
// be refused although its archive would fit.
func transferArchiveUpperBound(entryBytes []int64) int64 {
	var plain int64
	for _, n := range entryBytes {
		if n > 0 {
			plain += n
		}
	}
	plain += int64(len(entryBytes)+3)*1024 + 32<<20
	return plain + plain/1024 + 1<<20
}

// IsDirectlyRoutablePublicIP reports whether raw is a globally routable public
// IP another node can dial directly: node-to-node TCP:8124 transfer and the
// Modern Homelab inter-site link. The predicate lives with the inter-site
// link step table (stackkitcommand.DirectlyRoutablePublicIP); it trims
// whitespace, judges an IPv4-mapped IPv6 address as the IPv4 address it
// carries and never admits a zoned address.
func IsDirectlyRoutablePublicIP(raw string) bool {
	return stackkitcommand.DirectlyRoutablePublicIP(raw)
}

// ServerPublicIPv4 returns the first globally routable public IPv4 of a
// server runtime record: the lease addresses (runtime_public_ip,
// node_public_ip, public_ip) in that order, then the Guard-observed host
// public_ip, then host public_ips in order. Anything else, IPv6 included,
// is skipped; no candidate is false. It is an early filter only: on a
// self-enrolled server the address is what the server reports about itself,
// not proof of reachability, so the link slices must prove connectivity
// before they use it as a peer endpoint.
func ServerPublicIPv4(metadata map[string]any) (netip.Addr, bool) {
	for _, candidate := range serverAddressCandidates(metadata) {
		ip, err := netip.ParseAddr(strings.TrimSpace(candidate))
		if err != nil || ip.Zone() != "" {
			continue
		}
		ip = ip.Unmap()
		if ip.Is4() && IsDirectlyRoutablePublicIP(ip.String()) {
			return ip, true
		}
	}
	return netip.Addr{}, false
}

func serverAddressCandidates(metadata map[string]any) []string {
	candidates := []string{
		metricStringFromInterface(metadata[metadataKeyRuntimePublicIP]),
		metricStringFromInterface(metadata["node_public_ip"]),
		metricStringFromInterface(metadata["public_ip"]),
	}
	if host, ok := metadata["host"].(map[string]any); ok {
		if raw, ok := host["public_ip"].(string); ok {
			candidates = append(candidates, raw)
		}
		switch observed := host["public_ips"].(type) {
		case []any:
			for _, raw := range observed {
				if text, ok := raw.(string); ok {
					candidates = append(candidates, text)
				}
			}
		case []string:
			candidates = append(candidates, observed...)
		}
	}
	return candidates
}

func isLoopbackRelayURL(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !strings.EqualFold(parsed.Scheme, "http") {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return true
	}
	return false
}

// releaseSlot is the deferred release of the move's relay slot. It is skipped
// when the run keeps the slot (section 5.3).
func (m *nativeRelocation) releaseSlot(slot TransferRelaySlot) {
	if !m.keepSlot {
		m.cfg.TransferRelay.ReleaseSlot(slot)
	}
}

// formatTransferBytes names a size in GiB for the move's refusal reason.
func formatTransferBytes(n int64) string {
	return fmt.Sprintf("%.2f GiB", float64(n)/float64(1<<30))
}

// copyPhase moves the sealed archive to the destination: direct TCP:8124 when
// both nodes have routable public IPs, otherwise the relay. The direct path
// and the in-process relay are unchanged: both sides run at once. A presigned
// relay runs the upload to completion and the download only after it, so a
// failed side never leaves the other Guard busy in a copy that would fence the
// abort or the resume.
func (m *nativeRelocation) copyPhase(ctx context.Context, docs transferDocuments, direct bool, slot TransferRelaySlot) error {
	req := m.req
	var sendErr, fetchErr error
	var wg sync.WaitGroup
	if direct {
		m.outcome["transfer_transport"] = "direct"
		// A side that learns the move lost its execution stops the other
		// one; any other failure keeps origin/main's wait for both sides.
		serveCtx, cancelServe := context.WithCancel(ctx)
		fetchCtx, cancelFetch := context.WithCancel(ctx)
		defer cancelServe()
		defer cancelFetch()
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, sendErr = m.dispatch(serveCtx, "serve", req.Source, stackkitcommand.ApplicationTransferRequest{Step: stackkitcommand.TransferStepServe, OperationID: docs.operation, Peer: req.DestinationAddress}, nil)
			if lostExecution(sendErr, m.job) {
				cancelFetch()
			}
		}()
		go func() {
			defer wg.Done()
			_, fetchErr = m.dispatch(fetchCtx, "fetch", req.Destination, stackkitcommand.ApplicationTransferRequest{Step: stackkitcommand.TransferStepFetch, Peer: req.SourceAddress, ArchiveSHA256: docs.archive}, nil)
			if lostExecution(fetchErr, m.job) {
				cancelServe()
			}
		}()
		wg.Wait()
		if fetchErr != nil {
			return errors.Join(fetchErr, sendErr)
		}
		return nil
	}
	if slot.Presigned {
		// The signed manifest bounds the upload before a byte is copied.
		if bound := transferArchiveUpperBound(docs.entryBytes); bound > slot.MaxBytes {
			m.outcome["reason_code"] = "transfer_archive_too_large"
			return fmt.Errorf("the exported data measures up to %s uncompressed, more than the %s the transfer relay carries in one upload (an estimate: the encrypted archive is compressed and may be smaller)",
				formatTransferBytes(bound), formatTransferBytes(slot.MaxBytes))
		}
		push := stackkitcommand.ApplicationTransferRequest{Step: stackkitcommand.TransferStepPush, OperationID: docs.operation, RelayURL: slot.UploadURL, PresignedRelay: true}
		if _, err := m.dispatch(ctx, "push", req.Source, push, nil); err != nil {
			return fmt.Errorf("the upload to the transfer relay did not complete: %w", err)
		}
		fetch := stackkitcommand.ApplicationTransferRequest{Step: stackkitcommand.TransferStepFetch, RelayURL: slot.DownloadURL, PresignedRelay: true, ArchiveSHA256: docs.archive}
		if _, err := m.dispatch(ctx, "fetch", req.Destination, fetch, nil); err != nil {
			return fmt.Errorf("the download from the transfer relay did not complete: %w", err)
		}
		return nil
	}
	loopback := isLoopbackRelayURL(slot.UploadURL)
	pushCtx, cancelPush := context.WithCancel(ctx)
	fetchCtx, cancelFetch := context.WithCancel(ctx)
	defer cancelPush()
	defer cancelFetch()
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, sendErr = m.dispatch(pushCtx, "push", req.Source, stackkitcommand.ApplicationTransferRequest{
			Step:                  stackkitcommand.TransferStepPush,
			OperationID:           docs.operation,
			RelayURL:              slot.UploadURL,
			RelayToken:            slot.UploadToken,
			AllowInsecureLoopback: loopback,
		}, nil)
		if sendErr != nil {
			cancelFetch()
		}
	}()
	go func() {
		defer wg.Done()
		_, fetchErr = m.dispatch(fetchCtx, "fetch", req.Destination, stackkitcommand.ApplicationTransferRequest{
			Step:                  stackkitcommand.TransferStepFetch,
			RelayURL:              slot.DownloadURL,
			RelayToken:            slot.DownloadToken,
			AllowInsecureLoopback: loopback,
			ArchiveSHA256:         docs.archive,
		}, nil)
		if fetchErr != nil {
			cancelPush()
		}
	}()
	wg.Wait()
	if fetchErr != nil {
		return errors.Join(fetchErr, sendErr)
	}
	return nil
}
