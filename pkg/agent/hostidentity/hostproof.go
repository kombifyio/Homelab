package hostidentity

import (
	"errors"

	"github.com/kombifyio/homelab/pkg/guardidentity"
)

// ErrNoIdentityKey means no identity key is loaded, so nothing can be signed.
var ErrNoIdentityKey = errors.New("kombify Guard identity key is not available")

// MintHostProof signs a host proof for one verifier audience with the Guard
// identity key. The key stays inside the Manager: callers receive only the
// compact JWS. A Guard whose identity is revoked or needs recovery signs
// nothing, so a stale or cloned state directory cannot keep reach alive.
func (m *Manager) MintHostProof(in guardidentity.HostProofInput) (string, error) {
	proof, _, err := m.MintConnectProof(in)
	return proof, err
}

// MintConnectProof is MintHostProof with the renewals that led to exactly the
// signing key, so a rotation in between never pairs a proof with another key's
// history.
func (m *Manager) MintConnectProof(in guardidentity.HostProofInput) (string, []string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.key == nil {
		return "", nil, ErrNoIdentityKey
	}
	switch m.rec.State {
	case StateRevoked:
		return "", nil, ErrRevoked
	case StateRecoveryNeeded:
		return "", nil, ErrRecoveryNeeded
	}
	if !m.recordNamesLocked(m.key) {
		return "", nil, errors.New("the kombify Guard identity key is not the recorded one")
	}
	proof, err := guardidentity.SignHostProof(m.key, in)
	return proof, append([]string(nil), m.rec.KeySuccession...), err
}

func (m *Manager) MintPaperworkMoveProof(in guardidentity.HostProofInput, grant string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.key == nil {
		return "", ErrNoIdentityKey
	}
	switch m.rec.State {
	case StateRevoked:
		return "", ErrRevoked
	case StateRecoveryNeeded:
		return "", ErrRecoveryNeeded
	case StateBound:
	default:
		return "", errors.New("paperwork move proof requires a bound Guard")
	}
	return guardidentity.SignPaperworkMoveProof(m.key, in, grant)
}

// MintPaperworkPullProof retains node-key custody and refuses an identity that
// was revoked, needs recovery or has not yet been bound. Each call mints a new
// JTI; a retained pull session never turns into a bearer credential.
func (m *Manager) MintPaperworkPullProof(in guardidentity.HostProofInput, requestSHA256 string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.key == nil {
		return "", ErrNoIdentityKey
	}
	switch m.rec.State {
	case StateRevoked:
		return "", ErrRevoked
	case StateRecoveryNeeded:
		return "", ErrRecoveryNeeded
	case StateBound:
	default:
		return "", errors.New("paperwork pull proof requires a bound Guard")
	}
	return guardidentity.SignPaperworkPullProof(m.key, in, requestSHA256)
}

func (m *Manager) MintPaperworkSignInProof(in guardidentity.HostProofInput, body []byte) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.key == nil || m.rec.State != StateBound {
		return "", errors.New("paperwork sign-in proof requires a bound Guard")
	}
	return guardidentity.SignPaperworkSignInProof(m.key, in, body)
}

// MintConnectorProof vouches for the connector key of this server. Only a bound
// Guard does, with exactly its recorded key.
func (m *Manager) MintConnectorProof(in guardidentity.ConnectorProofInput) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.key == nil || m.rec.State != StateBound || !m.recordNamesLocked(m.key) {
		return "", errors.New("a connector proof requires a bound Guard")
	}
	return guardidentity.SignConnectorProof(m.key, in)
}
