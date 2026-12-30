package guardposture

import "time"

// Health values of `stackkit connector status`.
const (
	connectorUnavailable   = "unavailable"
	connectorOff           = "off"
	connectorRunning       = "running"
	connectorStopped       = "stopped"
	connectorUnpaired      = "unpaired"
	connectorSelfInstalled = "self-installed"
)

// KnownConnectorHealth reports a health of `stackkit connector status`.
func KnownConnectorHealth(health string) bool {
	switch health {
	case connectorUnavailable, connectorOff, connectorRunning, connectorStopped, connectorUnpaired, connectorSelfInstalled:
		return true
	}
	return false
}

// ConnectorReport is one observation of the kombify connector's service on a
// server: no account, connection, credential or text of the host.
type ConnectorReport struct {
	Status     string `json:"status"`
	ReasonCode string `json:"reason_code,omitempty"`
	Health     string `json:"health,omitempty"`
	// Verified: the installed program is the one its signed record names.
	Verified bool `json:"verified,omitempty"`
	// Paired: the server keeps a pairing. Nil from a StackKits release that does
	// not say.
	Paired *bool `json:"paired,omitempty"`
}

func (r *ConnectorReport) validate() error {
	if err := validateObservation(r.Status, r.ReasonCode, r.Health != "" || r.Verified || r.Paired != nil); err != nil {
		return err
	}
	if r.Status == ObservationObserved && !KnownConnectorHealth(r.Health) {
		return invalidReport("the connector health is unknown")
	}
	return nil
}

// ConnectorRecord is the latest connector observation of one Guard, as stored.
type ConnectorRecord struct {
	ConnectorReport
	ReportedAt time.Time `json:"reported_at"`
}

// Wire states of the connector projection.
const (
	ConnectorNotSupported      = "not_supported"
	ConnectorOff               = "off"
	ConnectorWaitingForPairing = "waiting_for_pairing"
	ConnectorRunning           = "running"
	ConnectorProblem           = "problem"
	ConnectorUnknown           = "unknown"
)

// Reason codes that say what the owner does about a connector.
const (
	// ReasonPairingEnded: kombify ended the pairing the server still keeps.
	ReasonPairingEnded = "connector_pairing_ended"
	// ReasonConnectorStopped: the service is on and does not keep running.
	ReasonConnectorStopped = "connector_stopped"
	// ReasonConnectorSelfInstalled: an earlier pairing command installed a
	// service that StackKits does not manage.
	ReasonConnectorSelfInstalled = "connector_self_installed"
	// ReasonConnectorUnverified: the program is not the one its record names.
	ReasonConnectorUnverified = "connector_unverified"
)

// ConnectorView is the projected state of a server's kombify connector. Running
// means that the paired service runs, not that kombify reaches it.
type ConnectorView struct {
	State      string     `json:"state"`
	ReasonCode string     `json:"reason_code,omitempty"`
	ObservedAt *time.Time `json:"observed_at,omitempty"`
}

// projectConnector never reads a missing, failed or old observation as off.
func (p Policy) projectConnector(posture *Posture, now time.Time) ConnectorView {
	if posture == nil || posture.Connector == nil {
		return ConnectorView{State: ConnectorUnknown, ReasonCode: ReasonNotObserved}
	}
	record := posture.Connector
	at := record.ReportedAt.UTC()
	view := ConnectorView{State: ConnectorUnknown, ObservedAt: &at}
	switch {
	case now.Sub(at) > p.observationMaxAge():
		view.ReasonCode = ReasonObservationStale
	case record.Status == ObservationUnsupported:
		view.State, view.ReasonCode = ConnectorNotSupported, record.ReasonCode
	case record.Status != ObservationObserved:
		view.ReasonCode = firstNonEmpty(record.ReasonCode, ReasonObservationFailed)
	case record.Health == connectorUnavailable:
		view.State = ConnectorNotSupported
	case record.Health == connectorSelfInstalled:
		view.State, view.ReasonCode = ConnectorProblem, ReasonConnectorSelfInstalled
	case !record.Verified:
		view.State, view.ReasonCode = ConnectorProblem, ReasonConnectorUnverified
	case record.Health == connectorRunning:
		view.State = ConnectorRunning
	case record.Health == connectorStopped:
		view.State, view.ReasonCode = ConnectorProblem, ReasonConnectorStopped
	case record.Health == connectorUnpaired:
		view.State, view.ReasonCode = ConnectorWaitingForPairing, ReasonPairingEnded
	case record.Health == connectorOff && record.Paired != nil && !*record.Paired:
		view.State = ConnectorWaitingForPairing
	case record.Health == connectorOff:
		view.State = ConnectorOff
	}
	return view
}
