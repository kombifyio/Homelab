package guardbinding

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"time"
)

const (
	// ConnectorPairingContractVersion names the statement below.
	ConnectorPairingContractVersion = "homelab.guard.connector-pairing/v1"
	// ConnectorPairingLifetime outlasts a few reach exchanges and little more,
	// so switching the way of pairing off reaches every host within minutes.
	ConnectorPairingLifetime = 5 * time.Minute

	connectorPairingSignatureDomain = "homelab.guard.connector-pairing/v1\x00"
)

// ConnectorPairingGrant is the control plane's word that this one server may
// ask kombify to pair its connector. The privileged executor needs it before
// it touches anything; the daemon that carries it can neither make nor extend
// one. It pairs nothing: the owner approves at kombify.
type ConnectorPairingGrant struct {
	ContractVersion string `json:"contract_version"`
	TenantID        string `json:"tenant_id"`
	WorkerID        string `json:"worker_id"`
	ServerID        string `json:"server_id"`
	// Enrollment is the enrollment of the server it was made for.
	Enrollment int64     `json:"enrollment"`
	IssuedAt   time.Time `json:"issued_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	KeyID      string    `json:"key_id,omitempty"`
	Signature  string    `json:"signature,omitempty"`
}

// NewConnectorPairingGrant builds an unsigned statement valid from now.
func NewConnectorPairingGrant(tenantID, workerID, serverID string, enrollment int64, now time.Time) ConnectorPairingGrant {
	now = now.UTC().Truncate(time.Second)
	return ConnectorPairingGrant{
		ContractVersion: ConnectorPairingContractVersion, TenantID: tenantID, WorkerID: workerID, ServerID: serverID,
		Enrollment: enrollment,
		IssuedAt:   now, ExpiresAt: now.Add(ConnectorPairingLifetime),
	}
}

// SignConnectorPairing sets the statement's key id and signature.
func (s *Signer) SignConnectorPairing(g *ConnectorPairingGrant) error {
	if s == nil || g == nil {
		return fmt.Errorf("a connector pairing statement needs a signer")
	}
	g.KeyID, g.Signature = s.pin.KeyID, ""
	message, err := g.signedMessage()
	if err != nil {
		return err
	}
	g.Signature = base64.RawURLEncoding.EncodeToString(ed25519.Sign(s.key, message))
	return nil
}

// connectorPairingClockSkew is how far this server's clock may be behind.
const connectorPairingClockSkew = time.Minute

// Verify admits the statement only signed by a pinned key, for exactly this
// Guard, for no enrollment before the last one root knows, and within its short
// lifetime. Without a pinned key none is admitted. The caller keeps the
// statement's enrollment with KeepEnrollment, so an earlier one never counts again.
func (g ConnectorPairingGrant) Verify(pins []PinnedKey, id GuardIdentity, now time.Time) *Denial {
	public, denial := pinnedPublicKey(pins, g.KeyID)
	if denial != nil {
		return denial
	}
	signature, err := base64.RawURLEncoding.DecodeString(g.Signature)
	if err != nil {
		return Denyf(CodeBindingMismatch, "the connector pairing signature is malformed")
	}
	message, err := g.signedMessage()
	if err != nil || !ed25519.Verify(public, message, signature) {
		return Denyf(CodeBindingMismatch, "the connector pairing signature does not verify")
	}
	switch {
	case g.ContractVersion != ConnectorPairingContractVersion:
		return Denyf(CodeContractUnsupported, "this connector pairing contract is not supported")
	case !id.Valid() || g.WorkerID != id.WorkerID || g.ServerID != id.ServerID || (id.TenantID != "" && g.TenantID != id.TenantID):
		return Denyf(CodeBindingMismatch, "the connector pairing statement names another Guard")
	case id.Enrollment == enrollmentUnreadable:
		return Denyf(CodeBindingMismatch, "this server's enrollment number cannot be read; pair with the text")
	case g.Enrollment < 1 || g.Enrollment < id.Enrollment:
		return Denyf(CodeBindingMismatch, "the connector pairing statement belongs to an earlier enrollment of this Guard")
	case g.IssuedAt.IsZero() || !g.ExpiresAt.After(g.IssuedAt) || g.ExpiresAt.Sub(g.IssuedAt) > ConnectorPairingLifetime:
		return Denyf(CodeBindingMismatch, "the connector pairing lifetime is not admitted")
	case now.Before(g.IssuedAt.Add(-connectorPairingClockSkew)):
		return Denyf(CodeBindingMismatch, "the connector pairing statement is not valid yet; check this server's clock")
	case !now.Before(g.ExpiresAt):
		return Denyf(CodeAuthorityExpired, "the connector pairing statement expired")
	}
	return nil
}

func (g ConnectorPairingGrant) signedMessage() ([]byte, error) {
	g.Signature = ""
	raw, err := json.Marshal(g)
	if err != nil {
		return nil, err
	}
	canonical, err := Canonicalize(raw)
	if err != nil {
		return nil, err
	}
	return append([]byte(connectorPairingSignatureDomain), canonical...), nil
}
