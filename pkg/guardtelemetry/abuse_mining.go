package guardtelemetry

import (
	"math"
	"path"
	"sort"
	"strings"
	"time"
)

// SanitizeProcessComm normalizes a Linux /proc/[pid]/comm value into a bounded,
// lowercase ASCII token without path components, arguments, or control bytes.
func SanitizeProcessComm(raw string) string {
	raw = strings.TrimSpace(strings.TrimRight(raw, "\x00\r\n"))
	if raw == "" {
		return ""
	}
	// Strip any path prefix defensively (comm never carries argv, only basename).
	raw = path.Base(strings.ReplaceAll(raw, "\\", "/"))
	raw = strings.ToLower(strings.TrimSpace(raw))
	var b strings.Builder
	b.Grow(min(len(raw), maxAbuseCommBytes))
	for i := 0; i < len(raw) && b.Len() < maxAbuseCommBytes; i++ {
		ch := raw[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '.' || ch == '_' || ch == '-' {
			b.WriteByte(ch)
		}
	}
	clean := b.String()
	if clean == "" {
		return ""
	}
	first := clean[0]
	if !((first >= 'a' && first <= 'z') || (first >= '0' && first <= '9')) {
		return ""
	}
	return clean
}
func (d *AbuseDetector) resetHighCPUStreakLocked() {
	d.highCPUStreakSamples = 0
	d.highCPUStreakDur = 0
	d.highCPULastSeenAt = time.Time{}
	d.highCPUPrevWasHigh = false
}

func (d *AbuseDetector) evaluateCryptoMiningLocked(now time.Time, raw AbuseRawSample) CryptoMiningResult {
	dayKey := now.Format("2006-01-02")
	if d.currentDay != dayKey {
		d.currentDay = dayKey
		d.daySustainedDur = 0
		d.highCPUStreakDur = 0
		d.pruneQualifiedDaysLocked(now)
	}

	cpuPct := clampPercent(raw.CPUPercent)
	if !raw.HasCPU {
		// Unobserved CPU delta (e.g. cold-start first /proc/stat read): never
		// accumulate duration across a missing sample.
		if !d.highCPULastSeenAt.IsZero() && now.Sub(d.highCPULastSeenAt) > d.cfg.MaxSampleStep {
			d.resetHighCPUStreakLocked()
		} else {
			d.highCPUPrevWasHigh = false
		}
	} else if cpuPct >= d.cfg.CPUThresholdPercent {
		consecutive := d.highCPUPrevWasHigh &&
			!d.highCPULastSeenAt.IsZero() &&
			now.After(d.highCPULastSeenAt) &&
			now.Sub(d.highCPULastSeenAt) <= d.cfg.MaxSampleStep
		if consecutive {
			d.highCPUStreakSamples++
			d.highCPUStreakDur += now.Sub(d.highCPULastSeenAt)
		} else {
			d.highCPUStreakSamples = 1
			d.highCPUStreakDur = 0
		}
		d.highCPULastSeenAt = now
		d.highCPUPrevWasHigh = true
		if d.highCPUStreakSamples >= d.cfg.MinConsecutiveSamples && d.highCPUStreakDur > d.daySustainedDur {
			d.daySustainedDur = d.highCPUStreakDur
		}
	} else {
		// Any low-CPU sample resets the active high-CPU streak so intermittent
		// duty-cycle spikes cannot accumulate into a sustained window.
		d.resetHighCPUStreakLocked()
	}

	if d.daySustainedDur >= d.cfg.SustainedCPUWindow {
		d.qualifiedDays[dayKey] = true
	}

	// Match allowlisted miner process names and Stratum / pool connections.
	var curProcs []string
	seenProc := map[string]bool{}
	for _, comm := range raw.ProcessComms {
		clean := SanitizeProcessComm(comm)
		if clean != "" && d.minerSet[clean] && !seenProc[clean] {
			seenProc[clean] = true
			curProcs = append(curProcs, clean)
		}
	}
	var curStratumPorts []int
	seenPort := map[int]bool{}
	stratumConns := 0
	for _, ep := range raw.OutboundEndpoints {
		isStratumPort := d.stratumPorts[ep.Port]
		isPoolIP := ep.Addr.IsValid() && d.poolIPs[ep.Addr.Unmap()]
		if isStratumPort || isPoolIP {
			stratumConns++
			if isStratumPort && !seenPort[int(ep.Port)] {
				seenPort[int(ep.Port)] = true
				curStratumPorts = append(curStratumPorts, int(ep.Port))
			}
		}
	}

	hasIndicator := len(curProcs) > 0 || stratumConns > 0 || raw.StratumRPCDetected
	if hasIndicator {
		if !d.indicatorLastSeenAt.IsZero() && now.Sub(d.indicatorLastSeenAt) > d.cfg.TransientGapTolerance {
			d.indicatorStreakSamples = 0
			d.matchedProcesses = map[string]bool{}
			d.matchedStratumPorts = map[int]bool{}
		}
		d.indicatorStreakSamples++
		d.indicatorLastSeenAt = now
		for _, p := range curProcs {
			if len(d.matchedProcesses) < maxAbuseReportedIndicators {
				d.matchedProcesses[p] = true
			}
		}
		for _, port := range curStratumPorts {
			if len(d.matchedStratumPorts) < maxAbuseReportedIndicators {
				d.matchedStratumPorts[port] = true
			}
		}
		d.lastStratumConns = stratumConns
		d.lastStratumRPC = raw.StratumRPCDetected
	} else if d.indicatorLastSeenAt.IsZero() || now.Sub(d.indicatorLastSeenAt) > d.cfg.TransientGapTolerance {
		d.indicatorStreakSamples = 0
		d.matchedProcesses = map[string]bool{}
		d.matchedStratumPorts = map[int]bool{}
		d.lastStratumConns = 0
		d.lastStratumRPC = false
	}

	consecutiveDays := d.consecutiveQualifiedDaysLocked(now)
	indicatorConfirmed := d.indicatorStreakSamples >= d.cfg.MinConsecutiveSamples
	todayQualified := d.qualifiedDays[dayKey]
	highCPUConfirmed := d.highCPUStreakSamples >= d.cfg.MinConsecutiveSamples

	// §6.1: sustained CPU >= 90% for 4h on 3 consecutive days together with a
	// miner process name, stratum JSON-RPC (mining.subscribe), or known pool
	// connection. Keep active across UTC midnight rollover while high CPU +
	// indicator remain active so alerts do not flap at 00:00 UTC.
	triggered := consecutiveDays >= d.cfg.ConsecutiveDays && indicatorConfirmed && (todayQualified || highCPUConfirmed)
	if triggered {
		d.cryptoActive = true
		d.cryptoClearSince = time.Time{}
	} else if d.cryptoActive {
		if d.cryptoClearSince.IsZero() {
			d.cryptoClearSince = now
		} else if now.Sub(d.cryptoClearSince) >= d.cfg.CryptoClearCooldown {
			d.cryptoActive = false
			d.cryptoClearSince = time.Time{}
		}
	}

	matchedProcs := sortedStringKeys(d.matchedProcesses, maxAbuseReportedIndicators)
	matchedPorts := sortedIntKeys(d.matchedStratumPorts, maxAbuseReportedIndicators)

	reason := ""
	if d.cryptoActive {
		reason = AbuseReasonCryptoMining
	}

	return CryptoMiningResult{
		Detected:              d.cryptoActive,
		ReasonCode:            reason,
		CPUPercent:            cpuPct,
		CPUThresholdPercent:   d.cfg.CPUThresholdPercent,
		SustainedSeconds:      int64(d.daySustainedDur / time.Second),
		RequiredSustainedSecs: int64(d.cfg.SustainedCPUWindow / time.Second),
		ConsecutiveDays:       consecutiveDays,
		RequiredDays:          d.cfg.ConsecutiveDays,
		MatchedProcesses:      matchedProcs,
		MatchedStratumPorts:   matchedPorts,
		StratumConnectionCnt:  d.lastStratumConns,
		StratumRPCDetected:    d.lastStratumRPC,
	}
}

func (d *AbuseDetector) pruneQualifiedDaysLocked(now time.Time) {
	keepAfter := now.UTC().AddDate(0, 0, -(d.cfg.ConsecutiveDays + 4))
	for day := range d.qualifiedDays {
		parsed, err := time.Parse("2006-01-02", day)
		if err != nil || parsed.Before(keepAfter) {
			delete(d.qualifiedDays, day)
		}
	}
}

func (d *AbuseDetector) consecutiveQualifiedDaysLocked(now time.Time) int {
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	anchor := today
	if !d.qualifiedDays[anchor.Format("2006-01-02")] {
		yesterday := today.AddDate(0, 0, -1)
		if !d.qualifiedDays[yesterday.Format("2006-01-02")] {
			return 0
		}
		anchor = yesterday
	}
	count := 0
	for cursor := anchor; d.qualifiedDays[cursor.Format("2006-01-02")]; cursor = cursor.AddDate(0, 0, -1) {
		count++
		if count >= 365 {
			break
		}
	}
	return count
}
func clampPercent(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return math.Round(v*10) / 10
}

func sortedStringKeys(set map[string]bool, limit int) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

func sortedIntKeys(set map[int]bool, limit int) []int {
	if len(set) == 0 {
		return nil
	}
	out := make([]int, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Ints(out)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}
