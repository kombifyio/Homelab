package androidwatchdog

import (
	"time"

	"github.com/kombifyio/homelab/pkg/availability"
	"github.com/kombifyio/homelab/pkg/guardpower"
)

// OutageVerdict is the closed, honest classification of a homelab outage.
// Single uncorroborated signals never claim a confirmed house-wide outage.
type OutageVerdict string

const (
	VerdictUnknown              OutageVerdict = "unknown"
	VerdictHealthy              OutageVerdict = "healthy"
	VerdictMainsOutageSuspected OutageVerdict = "mains_outage_suspected"
	VerdictServerPowerEvent     OutageVerdict = "server_power_event_suspected"
	VerdictISPOutageSuspected   OutageVerdict = "isp_outage_suspected"
	VerdictServerCrashSuspected OutageVerdict = "server_crash_suspected"
)

const MaxObservationAge = 5 * time.Minute

// Observation is a single Wi-Fi-bound watchdog probe reported by an Android
// Continuity Satellite. ExtraPlugged comes from Android BatteryManager.EXTRA_PLUGGED
// (> 0 means external power, 0 means unplugged); never BatteryManager charging status.
type Observation struct {
	ObservedAt                  time.Time `json:"observed_at"`
	ExtraPlugged                *int      `json:"extra_plugged,omitempty"`
	NonUPSOutletConfirmed       bool      `json:"non_ups_outlet_confirmed"`
	WifiBoundLANServerReachable *bool     `json:"wifi_bound_lan_server_reachable,omitempty"`
	WifiBoundWANReachable       *bool     `json:"wifi_bound_wan_reachable,omitempty"`
	CellularOutOfBandAvailable  bool      `json:"cellular_out_of_band_available"`
}

// OutageAssessment pairs the correlated outage verdict with explicit evidence reasons.
type OutageAssessment struct {
	Verdict     OutageVerdict `json:"verdict"`
	Reasons     []string      `json:"reasons"`
	PowerState  string        `json:"power_state"`
	ServerState string        `json:"server_state"`
}

// CorrelateOutage combines a satellite observation with Guard's UPS projection
// (guardpower.Project) and the server availability report (availability.BuildServerReport).
func CorrelateOutage(
	obs Observation,
	powerReport *guardpower.PowerReport,
	powerReportedAt time.Time,
	serverReport *availability.ServerReport,
	now time.Time,
) OutageAssessment {
	var validatedReport *guardpower.PowerReport
	if powerReport != nil && !powerReportedAt.IsZero() && !powerReportedAt.After(now) && powerReport.Validate(now) == nil {
		validatedReport = powerReport
	}
	powerView := guardpower.Project(validatedReport, powerReportedAt, now)
	serverState := "unknown"
	if serverReport != nil {
		for _, ep := range serverReport.Episodes {
			if ep.Ongoing && ep.State != "" {
				serverState = ep.State
				break
			}
		}
		if serverState == "unknown" && serverReport.ObservedSeconds > 0 {
			serverState = "connected"
		}
	}
	res := OutageAssessment{
		Verdict:     VerdictUnknown,
		Reasons:     []string{},
		PowerState:  powerView.State,
		ServerState: serverState,
	}

	if obs.ObservedAt.IsZero() || obs.ObservedAt.After(now.Add(5*time.Minute)) || now.Sub(obs.ObservedAt) > MaxObservationAge {
		res.Reasons = append(res.Reasons, "observation_stale_or_missing")
		return res
	}
	if obs.ExtraPlugged == nil || obs.WifiBoundLANServerReachable == nil || obs.WifiBoundWANReachable == nil {
		res.Reasons = append(res.Reasons, "probe_signals_incomplete")
		return res
	}

	mainsPresent := *obs.ExtraPlugged > 0
	lanReachable := *obs.WifiBoundLANServerReachable
	wanReachable := *obs.WifiBoundWANReachable
	guardPowerEvent := powerView.State == guardpower.StateOnBattery || powerView.State == guardpower.StateShutdown

	if mainsPresent && lanReachable && wanReachable {
		if guardPowerEvent {
			res.Verdict = VerdictServerPowerEvent
			res.Reasons = append(res.Reasons, "satellite_mains_up_guard_power_event")
			return res
		}
		res.Verdict = VerdictHealthy
		res.Reasons = append(res.Reasons, "mains_lan_wan_ok")
		return res
	}

	// ISP / router WAN loss: server is still reachable over Wi-Fi LAN while Wi-Fi-bound WAN failed.
	if lanReachable && !wanReachable {
		res.Verdict = VerdictISPOutageSuspected
		res.Reasons = append(res.Reasons, "lan_up_wifi_wan_down")
		return res
	}

	// Mains outage requires non-UPS outlet confirmation PLUS corroboration
	// (either Guard UPS on-battery/shutdown OR simultaneous LAN + WAN loss).
	if !mainsPresent {
		if !obs.NonUPSOutletConfirmed {
			res.Reasons = append(res.Reasons, "unplugged_outlet_unconfirmed")
			return res
		}
		if guardPowerEvent {
			res.Verdict = VerdictMainsOutageSuspected
			res.Reasons = append(res.Reasons, "mains_lost_corroborated_by_guardpower")
			return res
		}
		if !lanReachable && !wanReachable {
			res.Verdict = VerdictMainsOutageSuspected
			res.Reasons = append(res.Reasons, "mains_lost_corroborated_by_lan_and_wan_loss")
			return res
		}
		res.Reasons = append(res.Reasons, "unplugged_without_network_corroboration")
		return res
	}

	// Server crash vs. server-local power event when satellite mains and Wi-Fi WAN are up.
	if mainsPresent && wanReachable && !lanReachable {
		if guardPowerEvent {
			res.Verdict = VerdictServerPowerEvent
			res.Reasons = append(res.Reasons, "server_down_during_guardpower_event")
			return res
		}
		res.Verdict = VerdictServerCrashSuspected
		res.Reasons = append(res.Reasons, "mains_and_wan_up_lan_server_down")
		return res
	}

	res.Reasons = append(res.Reasons, "ambiguous_signal_combination")
	return res
}
