package discovery

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/grandcat/zeroconf"

	"github.com/kombifyio/homelab/pkg/fulllocal"
)

type passiveMDNSEvent struct {
	ip       string
	hostname string
}

// ScanPassive performs a passive network scan using ARP and ping.
// Accepts an optional onProgress callback which is invoked during the scan with
// intermediate progress updates (useful for streaming progress to callers).
func (s *Scanner) ScanPassive(ctx context.Context, req *ScanRequest, onProgress func(*ScanResult)) (*ScanResult, error) {
	result := &ScanResult{
		ScanID:    generateScanID(),
		Status:    ScanStatusRunning,
		Profile:   ProfilePassive,
		Subnet:    req.Subnet,
		StartedAt: time.Now(),
		Devices:   make([]DiscoveredDevice, 0),
	}

	var resultMu sync.Mutex
	emitProgress := func() {
		if onProgress == nil {
			return
		}
		resultMu.Lock()
		snap := cloneScanResultLocked(result)
		resultMu.Unlock()
		onProgress(snap)
	}

	hosts, err := s.resolvePassiveScanHosts(req, result, &resultMu)
	if err != nil {
		return result, err
	}
	excludeSet := s.passiveScanExclusions(req)

	resultMu.Lock()
	result.TotalHosts = len(hosts)
	resultMu.Unlock()

	// If mDNS is enabled, start a passive listener that will inject discovered hosts.
	seenIPs := make(map[string]bool, len(hosts))
	for _, h := range hosts {
		seenIPs[h] = true
	}
	var mdnsEvents <-chan passiveMDNSEvent
	var mdnsErrors <-chan error
	var mdnsCancel context.CancelFunc
	if req.Mdns {
		mdnsEvents, mdnsErrors, mdnsCancel = startPassiveMDNSListener(ctx)
		defer mdnsCancel()
	}

	concurrency, timeout := s.passiveScanLimits(req, result, &resultMu)
	deviceChan, probeErr := s.startPassiveHostProbes(ctx, hosts, excludeSet, concurrency, timeout)
	if probeErr != nil {
		markPassiveScanCancelled(result, &resultMu)
		return result, probeErr
	}
	if collectErr := collectPassiveScanResults(ctx, result, &resultMu, emitProgress, deviceChan, mdnsEvents, mdnsErrors, mdnsCancel, excludeSet, seenIPs); collectErr != nil {
		return result, collectErr
	}

	enrichPassiveResultsFromARP(result, &resultMu, emitProgress)

	now := time.Now()
	resultMu.Lock()
	result.CompletedAt = &now
	result.Status = ScanStatusCompleted
	resultMu.Unlock()

	emitProgress()

	return result, nil
}

// Resolver setup can outlive cancellation. The listener only sends events
// and errors, so the scan can return without waiting for it or risking late
// changes to the result or progress callbacks.
func startPassiveMDNSListener(ctx context.Context) (<-chan passiveMDNSEvent, <-chan error, context.CancelFunc) {
	mdnsCtx, cancel := context.WithCancel(ctx)
	events := make(chan passiveMDNSEvent, 128)
	// ListenMDNS reports at most one error, even if the event buffer is full.
	errs := make(chan error, 1)
	go func() {
		err := ListenMDNS(mdnsCtx, func(entry *zeroconf.ServiceEntry) {
			forwardPassiveMDNSEntry(mdnsCtx, entry, events)
		})
		if err != nil && !errors.Is(err, context.Canceled) {
			errs <- err
		}
	}()
	return events, errs, cancel
}

func forwardPassiveMDNSEntry(ctx context.Context, entry *zeroconf.ServiceEntry, events chan<- passiveMDNSEvent) {
	if entry == nil {
		return
	}
	for _, ip := range entry.AddrIPv4 {
		select {
		case <-ctx.Done():
			return
		default:
		}
		select {
		case events <- passiveMDNSEvent{ip: ip.String(), hostname: entry.Instance}:
		default:
			// drop if caller is behind
		}
	}
}

// enrichPassiveResultsFromARP fills missing MAC addresses from the OS ARP cache.
func enrichPassiveResultsFromARP(result *ScanResult, resultMu *sync.Mutex, emitProgress func()) {
	arpCache, err := GetARPCache()
	if err != nil {
		return
	}
	resultMu.Lock()
	for i := range result.Devices {
		if result.Devices[i].MAC != "" {
			continue
		}
		if mac, ok := arpCache[result.Devices[i].IP]; ok {
			result.Devices[i].MAC = mac
			result.Devices[i].DeviceID = GenerateDeviceID(mac, result.Devices[i].IP)
		}
	}
	resultMu.Unlock()
	emitProgress()
}

func (s *Scanner) resolvePassiveScanHosts(req *ScanRequest, result *ScanResult, resultMu *sync.Mutex) ([]string, error) {
	subnet := req.Subnet
	if subnet == "" {
		subnets, err := s.GetLocalSubnets()
		if err != nil {
			markPassiveScanFailed(result, resultMu, err)
			return nil, err
		}
		if len(subnets) > 0 {
			subnet = subnets[0]
		}
	}
	if subnet == "" {
		err := errors.New("no subnet to scan")
		markPassiveScanFailed(result, resultMu, err)
		return nil, err
	}
	resultMu.Lock()
	result.Subnet = subnet
	resultMu.Unlock()
	hosts, err := s.passiveScanSubnetHosts(req, subnet, result, resultMu)
	if err != nil {
		return nil, err
	}
	for i, host := range hosts {
		admitted, err := fulllocal.AdmitIP(host)
		if err != nil {
			markPassiveScanFailed(result, resultMu, err)
			return nil, err
		}
		hosts[i] = admitted
	}
	if req.DetectTailscale {
		var omitted error
		hosts, omitted = s.appendTailscaleHosts(hosts)
		if omitted != nil {
			if len(hosts) == 0 {
				markPassiveScanFailed(result, resultMu, omitted)
				return nil, omitted
			}
			resultMu.Lock()
			result.Errors = append(result.Errors, "automatic Tailscale peers omitted: "+omitted.Error())
			resultMu.Unlock()
		}
	}
	return hosts, nil
}

func (s *Scanner) passiveScanSubnetHosts(req *ScanRequest, subnet string, result *ScanResult, resultMu *sync.Mutex) ([]string, error) {
	limit := s.config.SampleLimit
	if limit <= 0 {
		limit = 4096
	}
	if len(req.TargetIPs) > 0 {
		if len(req.TargetIPs) <= limit {
			return slices.Clone(req.TargetIPs), nil
		}
		resultMu.Lock()
		result.Errors = append(result.Errors, fmt.Sprintf("target_ips truncated: %d -> %d", len(req.TargetIPs), limit))
		resultMu.Unlock()
		return slices.Clone(req.TargetIPs[:limit]), nil
	}
	total, err := estimateIPv4HostCount(subnet)
	if err != nil {
		markPassiveScanFailed(result, resultMu, err)
		return nil, err
	}
	if total <= limit {
		hosts, expandErr := expandSubnet(subnet)
		if expandErr != nil {
			markPassiveScanFailed(result, resultMu, expandErr)
		}
		return hosts, expandErr
	}
	hosts, sampleErr := sampleIPv4Hosts(subnet, limit)
	if sampleErr != nil {
		markPassiveScanFailed(result, resultMu, sampleErr)
		return nil, sampleErr
	}
	resultMu.Lock()
	result.Errors = append(result.Errors, fmt.Sprintf("sampled subnet: scanning %d of %d hosts", len(hosts), total))
	resultMu.Unlock()
	return hosts, nil
}

func markPassiveScanFailed(result *ScanResult, resultMu *sync.Mutex, err error) {
	resultMu.Lock()
	result.Status = ScanStatusFailed
	result.Errors = append(result.Errors, err.Error())
	resultMu.Unlock()
}

func (s *Scanner) appendTailscaleHosts(hosts []string) ([]string, error) {
	var omitted error
	interfaces, _ := s.GetLocalInterfaces()
	for _, iface := range interfaces {
		if !strings.Contains(strings.ToLower(iface.Name), "tailscale") {
			continue
		}
		for _, subnet := range iface.Subnets {
			more, err := expandSubnet(subnet)
			if err != nil {
				continue
			}
			for _, host := range more {
				if containsString(hosts, host) {
					continue
				}
				admitted, err := fulllocal.AdmitIP(host)
				if err != nil {
					omitted = err
					continue
				}
				hosts = append(hosts, admitted)
			}
		}
	}
	return hosts, omitted
}

func (s *Scanner) passiveScanExclusions(req *ScanRequest) map[string]bool {
	excluded := make(map[string]bool)
	for _, ip := range req.ExcludeIPs {
		excluded[ip] = true
	}
	if s.config.ExcludeLocalIPs {
		localIPs, _ := s.GetLocalIPs()
		for _, ip := range localIPs {
			excluded[ip] = true
		}
	}
	return excluded
}

func (s *Scanner) passiveScanLimits(req *ScanRequest, result *ScanResult, resultMu *sync.Mutex) (int, time.Duration) {
	concurrency := s.config.MaxConcurrent
	if concurrency <= 0 {
		concurrency = 50
	}
	if req.MaxConcurrent > 0 {
		if req.MaxConcurrent > concurrency {
			resultMu.Lock()
			result.Errors = append(result.Errors, fmt.Sprintf("max_concurrent clamped: %d -> %d", req.MaxConcurrent, concurrency))
			resultMu.Unlock()
		} else {
			concurrency = req.MaxConcurrent
		}
	}
	timeout := time.Duration(s.config.DefaultTimeout) * time.Second
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	if req.TimeoutSeconds <= 0 {
		return concurrency, timeout
	}
	requested := time.Duration(req.TimeoutSeconds) * time.Second
	if requested <= 60*time.Second {
		return concurrency, requested
	}
	resultMu.Lock()
	result.Errors = append(result.Errors, fmt.Sprintf("timeout_seconds clamped: %ds -> 60s", req.TimeoutSeconds))
	resultMu.Unlock()
	return concurrency, 60 * time.Second
}

func (s *Scanner) startPassiveHostProbes(
	ctx context.Context,
	hosts []string,
	excluded map[string]bool,
	concurrency int,
	timeout time.Duration,
) (<-chan *DiscoveredDevice, error) {
	var wg sync.WaitGroup
	devices := make(chan *DiscoveredDevice, len(hosts))
	semaphore := make(chan struct{}, concurrency)
	for _, host := range hosts {
		if excluded[host] {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		wg.Add(1)
		go func(ip string) {
			defer wg.Done()
			select {
			case semaphore <- struct{}{}:
				defer func() { <-semaphore }()
			case <-ctx.Done():
				return
			}
			if device := s.probeHost(ctx, ip, timeout); device != nil {
				devices <- device
			}
		}(host)
	}
	go func() {
		wg.Wait()
		close(devices)
	}()
	return devices, nil
}

func markPassiveScanCancelled(result *ScanResult, resultMu *sync.Mutex) {
	resultMu.Lock()
	result.Status = ScanStatusCancelled
	resultMu.Unlock()
}

func collectPassiveScanResults(
	ctx context.Context,
	result *ScanResult,
	resultMu *sync.Mutex,
	emitProgress func(),
	hostCh <-chan *DiscoveredDevice,
	mdnsCh <-chan passiveMDNSEvent,
	mdnsErrors <-chan error,
	mdnsCancel context.CancelFunc,
	excluded map[string]bool,
	seenIPs map[string]bool,
) error {
	var mdnsDrain <-chan time.Time
	mdnsAdded := 0
	const mdnsMax = 512
	for hostCh != nil || mdnsCh != nil {
		select {
		case device, ok := <-hostCh:
			if !ok {
				hostCh = nil
				if mdnsCancel != nil {
					mdnsCancel()
					mdnsDrain = time.After(250 * time.Millisecond)
				}
				continue
			}
			appendPassiveProbeResult(result, resultMu, *device)
			emitProgress()
		case event := <-mdnsCh:
			event, ok := admitPassiveMDNSEvent(event, excluded, seenIPs)
			if !ok || mdnsAdded >= mdnsMax {
				continue
			}
			seenIPs[event.ip] = true
			mdnsAdded++
			appendPassiveMDNSResult(result, resultMu, event)
			emitProgress()
		case err := <-mdnsErrors:
			resultMu.Lock()
			result.Errors = append(result.Errors, "mdns: "+err.Error())
			resultMu.Unlock()
			emitProgress()
		case <-ctx.Done():
			markPassiveScanCancelled(result, resultMu)
			return ctx.Err()
		case <-mdnsDrain:
			mdnsCh = nil
		}
	}
	return nil
}

// admitPassiveMDNSEvent returns the event with its admitted address, and false
// when the address is refused, empty, excluded or already known.
func admitPassiveMDNSEvent(event passiveMDNSEvent, excluded, seenIPs map[string]bool) (passiveMDNSEvent, bool) {
	admitted, err := fulllocal.AdmitIP(event.ip)
	if err != nil {
		return event, false
	}
	event.ip = admitted
	return event, admitted != "" && !excluded[admitted] && !seenIPs[admitted]
}

func appendPassiveProbeResult(result *ScanResult, resultMu *sync.Mutex, device DiscoveredDevice) {
	resultMu.Lock()
	result.Devices = append(result.Devices, device)
	result.ScannedHosts++
	if result.TotalHosts > 0 {
		result.Progress = (result.ScannedHosts * 100) / result.TotalHosts
	}
	resultMu.Unlock()
}

func appendPassiveMDNSResult(result *ScanResult, resultMu *sync.Mutex, event passiveMDNSEvent) {
	device := DiscoveredDevice{
		DeviceID:         GenerateDeviceID("", event.ip),
		IP:               event.ip,
		Hostname:         event.hostname,
		DiscoveryProfile: ProfilePassive,
		ProbeStatus:      ProbeStatusPending,
		FirstSeen:        time.Now(),
		LastSeen:         time.Now(),
		Confidence:       0.5,
	}
	resultMu.Lock()
	result.Devices = append(result.Devices, device)
	result.TotalHosts++
	if result.TotalHosts > 0 {
		result.Progress = (result.ScannedHosts * 100) / result.TotalHosts
	}
	resultMu.Unlock()
}
