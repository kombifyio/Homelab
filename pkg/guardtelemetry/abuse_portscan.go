package guardtelemetry

import (
	"net/netip"
	"time"
)

func isPrivateOrLocalDest(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	if addr.IsUnspecified() || addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() {
		return true
	}
	for _, prefix := range privateOrLocalPrefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

type destPair struct {
	addr netip.Addr
	port uint16
}

func (d *AbuseDetector) pruneSeenSocketsLocked(now time.Time) {
	ttl := max(2*d.cfg.PortScanWindow, 2*time.Minute)
	cutoff := now.Add(-ttl)
	for k, seenAt := range d.seenSockets {
		if seenAt.Before(cutoff) {
			delete(d.seenSockets, k)
		}
	}
	for k, seenAt := range d.seenLegacyPairs {
		if seenAt.Before(cutoff) {
			delete(d.seenLegacyPairs, k)
		}
	}
}

func (d *AbuseDetector) recordSeenSocketLocked(sk socketKey, now time.Time) {
	if _, exists := d.seenSockets[sk]; exists {
		d.seenSockets[sk] = now
		return
	}
	if len(d.seenSockets) >= maxAbuseSeenSockets {
		for k, seenAt := range d.seenSockets {
			if seenAt.Before(now) {
				delete(d.seenSockets, k)
				if len(d.seenSockets) < maxAbuseSeenSockets/2 {
					break
				}
			}
		}
	}
	if len(d.seenSockets) < maxAbuseSeenSockets {
		d.seenSockets[sk] = now
	}
}

func (d *AbuseDetector) recordSeenLegacyLocked(lk legacySocketKey, now time.Time) {
	if _, exists := d.seenLegacyPairs[lk]; exists {
		d.seenLegacyPairs[lk] = now
		return
	}
	if len(d.seenLegacyPairs) >= maxAbuseSeenSockets {
		for k, seenAt := range d.seenLegacyPairs {
			if seenAt.Before(now) {
				delete(d.seenLegacyPairs, k)
				if len(d.seenLegacyPairs) < maxAbuseSeenSockets/2 {
					break
				}
			}
		}
	}
	if len(d.seenLegacyPairs) < maxAbuseSeenSockets {
		d.seenLegacyPairs[lk] = now
	}
}

func (d *AbuseDetector) evaluatePortScanLocked(now time.Time, raw AbuseRawSample) PortScanResult {
	cutoff := now.Add(-d.cfg.PortScanWindow)
	kept := d.portScanHistory[:0]
	for _, snap := range d.portScanHistory {
		if !snap.at.Before(cutoff) {
			kept = append(kept, snap)
		}
	}
	d.portScanHistory = kept
	d.pruneSeenSocketsLocked(now)

	isBaseline := !d.hasSocketBaseline
	d.hasSocketBaseline = true

	var newEndpoints []OutboundEndpoint
	for _, ep := range raw.OutboundEndpoints {
		if !ep.Addr.IsValid() || ep.Port == 0 || isPrivateOrLocalDest(ep.Addr) {
			continue
		}
		addr := ep.Addr.Unmap()
		ep.Addr = addr
		if ep.SYNSent {
			if ep.Inode > 0 {
				d.recordSeenSocketLocked(socketKey{netNS: ep.NetNS, inode: ep.Inode}, now)
			} else {
				d.recordSeenLegacyLocked(legacySocketKey{netNS: ep.NetNS, addr: addr, port: ep.Port}, now)
			}
			if len(newEndpoints) < maxAbuseAggregatedPairs {
				newEndpoints = append(newEndpoints, ep)
			}
			continue
		}
		// ESTABLISHED sockets count toward the 1-minute port-scan window only
		// when their (netns, inode) is newly observed after the cold-start
		// baseline snapshot, so steady-state long-lived connections never
		// trigger port-scan false positives.
		var alreadySeen bool
		if ep.Inode > 0 {
			sk := socketKey{netNS: ep.NetNS, inode: ep.Inode}
			_, alreadySeen = d.seenSockets[sk]
			d.recordSeenSocketLocked(sk, now)
		} else {
			lk := legacySocketKey{netNS: ep.NetNS, addr: addr, port: ep.Port}
			_, alreadySeen = d.seenLegacyPairs[lk]
			d.recordSeenLegacyLocked(lk, now)
		}
		if !isBaseline && !alreadySeen && len(newEndpoints) < maxAbuseAggregatedPairs {
			newEndpoints = append(newEndpoints, ep)
		}
	}

	d.portScanHistory = append(d.portScanHistory, portScanSnapshot{
		at:        now,
		endpoints: newEndpoints,
		synSent:   max(raw.OutboundSYNSent, 0),
	})
	if len(d.portScanHistory) > maxAbuseHistorySnapshots {
		d.portScanHistory = d.portScanHistory[len(d.portScanHistory)-maxAbuseHistorySnapshots:]
	}

	if raw.OutboundSYNSent > d.cfg.MaxOutboundSYNSent {
		d.highSYNSentSamples++
	} else {
		d.highSYNSentSamples = 0
	}

	destPairs := make(map[destPair]struct{})
	hostsByPort := make(map[uint16]map[netip.Addr]struct{})
	maxSYNSent := 0
	for _, snap := range d.portScanHistory {
		if snap.synSent > maxSYNSent {
			maxSYNSent = snap.synSent
		}
		for _, ep := range snap.endpoints {
			if !ep.Addr.IsValid() || ep.Port == 0 {
				continue
			}
			addr := ep.Addr.Unmap()
			if len(destPairs) < maxAbuseAggregatedPairs {
				destPairs[destPair{addr: addr, port: ep.Port}] = struct{}{}
			}
			hosts := hostsByPort[ep.Port]
			if hosts == nil {
				if len(hostsByPort) >= maxAbuseAggregatedPairs {
					continue
				}
				hosts = make(map[netip.Addr]struct{})
				hostsByPort[ep.Port] = hosts
			}
			if len(hosts) < maxAbuseHostsPerPort {
				hosts[addr] = struct{}{}
			}
		}
	}

	maxHostsSinglePort := 0
	topScannedPort := 0
	for port, hosts := range hostsByPort {
		n := len(hosts)
		if n > maxHostsSinglePort || (n == maxHostsSinglePort && n > 0 && int(port) < topScannedPort) {
			maxHostsSinglePort = n
			topScannedPort = int(port)
		}
	}
	distinctPairs := len(destPairs)

	reason := ""
	switch {
	case distinctPairs > d.cfg.MaxDistinctDestPortPairsPerMinute:
		reason = AbuseReasonPortScanDestPairs
	case maxHostsSinglePort > d.cfg.MaxDistinctHostsSinglePortPerMinute:
		reason = AbuseReasonPortScanHostFanout
	case d.highSYNSentSamples >= d.cfg.PortScanMinSYNSamples:
		reason = AbuseReasonPortScanSYNSentBurst
	}

	if reason != "" {
		d.portScanActive = true
		d.portScanReason = reason
		d.portScanClearSince = time.Time{}
	} else if d.portScanActive {
		if d.portScanClearSince.IsZero() {
			d.portScanClearSince = now
		} else if now.Sub(d.portScanClearSince) >= d.cfg.PortScanClearCooldown {
			d.portScanActive = false
			d.portScanReason = ""
			d.portScanClearSince = time.Time{}
		}
	}

	return PortScanResult{
		Detected:                 d.portScanActive,
		ReasonCode:               d.portScanReason,
		WindowSeconds:            int64(d.cfg.PortScanWindow / time.Second),
		DistinctDestPortPairs:    distinctPairs,
		DestPortPairsThreshold:   d.cfg.MaxDistinctDestPortPairsPerMinute,
		MaxHostsSinglePort:       maxHostsSinglePort,
		HostsSinglePortThreshold: d.cfg.MaxDistinctHostsSinglePortPerMinute,
		TopScannedPort:           topScannedPort,
		OutboundSYNSent:          maxSYNSent,
		SYNSentThreshold:         d.cfg.MaxOutboundSYNSent,
	}
}
