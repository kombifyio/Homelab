// Package hostidentity is the agent side of kombify Guard's host-bound
// identity: it owns the Ed25519 identity key and the local enrollment state
// machine on the server, redeems a pairing capability, and proves possession
// of the key on every request to the control plane.
//
// Local enrollment states:
//
//	unbound          no binding with the control plane is known
//	redeeming        a redemption attempt started; credential not yet confirmed
//	bound            the control plane confirmed the credential with a valid proof
//	recovery-needed  the binding cannot be completed without a new capability
//	revoked          the control plane revoked this identity; the Guard stops executing
package hostidentity

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/kombifyio/homelab/internal/privatefs"
	"github.com/kombifyio/homelab/pkg/guardidentity"
)

// State is the local enrollment state.
type State string

const (
	StateUnbound        State = "unbound"
	StateRedeeming      State = "redeeming"
	StateBound          State = "bound"
	StateRecoveryNeeded State = "recovery-needed"
	StateRevoked        State = "revoked"
)

const (
	recordSchema = "kombify.guard.enrollment-state/v1"
	keyFileName  = "identity.key"
	nextKeyName  = "identity.key.next"
	// spentKeyName is the staged copy after its key was installed, until it is
	// wiped: a wipe a crash interrupted never looks like a staged key.
	spentKeyName   = "identity.key.spent"
	recordFileName = "enrollment-state.json"
	// EnrollmentFileName is the state-directory copy of the enrollment
	// response used when the configured enrollment path is read-only.
	EnrollmentFileName = "agent-enrollment.json"
	bootstrapFileName  = "bootstrap.json"
	// DefaultRotateAfter is the key age after which the Guard rotates its key.
	DefaultRotateAfter = 90 * 24 * time.Hour
)

// ErrKeyLost means the state says the identity was bound but its key is gone.
var ErrKeyLost = errors.New("kombify Guard identity key is missing; the server must be paired again")

// Record is the non-secret local enrollment state persisted beside the key.
type Record struct {
	Schema        string    `json:"schema"`
	State         State     `json:"state"`
	AttemptID     string    `json:"attempt_id,omitempty"`
	KeyThumbprint string    `json:"key_thumbprint,omitempty"`
	KeyCreatedAt  time.Time `json:"key_created_at,omitempty"`
	// KeySuccession holds the last renewals of the key, oldest first, each
	// stated by the older key (guardidentity.SignKeySuccession). Not a secret.
	KeySuccession []string `json:"key_succession,omitempty"`
	// PendingSuccession is the statement sent with the staged key; the commit
	// moves it to KeySuccession.
	PendingSuccession string `json:"pending_succession,omitempty"`
	// EnrollmentAttemptID names the attempt whose enrollment response is
	// persisted, so a crash after persistence resumes at confirmation.
	EnrollmentAttemptID string    `json:"enrollment_attempt_id,omitempty"`
	Reason              string    `json:"reason,omitempty"`
	UpdatedAt           time.Time `json:"updated_at"`
}

// Manager owns the identity key and the enrollment record in one directory.
type Manager struct {
	dir  string
	root *os.Root
	now  func() time.Time

	mu  sync.Mutex
	rec Record
	key ed25519.PrivateKey

	// rebindReady is closed once a stored tenant rebind became ready in this
	// process (tenant_rebind.go).
	rebindReady     chan struct{}
	rebindReadyOnce sync.Once
}

// Open prepares the state directory and loads the enrollment record. A missing
// record is the unbound state; an unreadable one is set aside and treated as
// unbound, because the control plane remains the authority on the binding.
func Open(dir string) (*Manager, error) {
	if dir == "" {
		return nil, errors.New("kombify Guard state directory is not configured")
	}
	root, err := privatefs.Open(dir)
	if err != nil {
		return nil, fmt.Errorf("admit kombify Guard state directory: %w", err)
	}
	m := &Manager{dir: dir, root: root, now: func() time.Time { return time.Now().UTC() }}
	m.rec = Record{Schema: recordSchema, State: StateUnbound}
	data, err := privatefs.ReadFile(m.root, recordFileName)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		_ = root.Close()
		return nil, fmt.Errorf("read kombify Guard enrollment state: %w", err)
	default:
		var loaded Record
		if json.Unmarshal(data, &loaded) == nil && loaded.Schema == recordSchema && validState(loaded.State) {
			m.rec = loaded
		} else {
			_ = m.root.Rename(recordFileName, recordFileName+".corrupt")
		}
	}
	return m, nil
}

func validState(state State) bool {
	switch state {
	case StateUnbound, StateRedeeming, StateBound, StateRecoveryNeeded, StateRevoked:
		return true
	}
	return false
}

// Dir returns the state directory.
func (m *Manager) Dir() string { return m.dir }

// OpenCustodyRoot gives a lifecycle consumer its own descriptor for this
// admitted directory. The consumer closes it; no pathname is reopened.
func (m *Manager) OpenCustodyRoot() (*os.Root, error) { return m.root.OpenRoot(".") }

// Record returns a copy of the current enrollment record.
func (m *Manager) Record() Record {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.rec
}

func (m *Manager) saveLocked() error {
	m.rec.Schema = recordSchema
	m.rec.UpdatedAt = m.now()
	data, err := json.MarshalIndent(m.rec, "", "  ")
	if err != nil {
		return err
	}
	return privatefs.Replace(m.root, recordFileName, append(data, '\n'), 0o600)
}

// SetState persists a state transition with a non-secret reason.
func (m *Manager) SetState(state State, reason string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rec.State, m.rec.Reason = state, reason
	return m.saveLocked()
}

// ReasonDecommissioned is recorded when a revoked Guard destroyed its secrets.
const ReasonDecommissioned = "decommissioned"

// Decommission destroys everything that could authenticate this server to the
// control plane after the control plane confirmed the identity's revocation: the
// identity key (and a staged rotation key), a persisted pairing capability and
// the enrollment responses, which carry the worker credential. Only the
// non-secret record stays, in the revoked state, so a restart idles instead of
// starting a new enrollment on its own. A new pairing capability starts over.
// It is safe to repeat.
func (m *Manager) Decommission(enrollmentPaths ...string) error {
	return m.decommission(false, enrollmentPaths)
}

// DecommissionKeepingKey is Decommission for a server that still holds command
// evidence of the revoked binding, or a handoff receipt for it: the identity
// key stays, because it is the only proof the control plane can check that a
// later pairing comes from this server. The control plane revoked the
// identity, so the key authenticates nothing; the next pairing proves it, and
// a pairing with another tenant is refused until that tenant's owner
// confirmed a handoff for exactly this key (Guard G04). The credential, a
// staged rotation key and the pairing capability are destroyed as usual.
func (m *Manager) DecommissionKeepingKey(enrollmentPaths ...string) error {
	return m.decommission(true, enrollmentPaths)
}

func (m *Manager) decommission(keepKey bool, enrollmentPaths []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var failure error
	secrets := []string{keyFileName, nextKeyName, spentKeyName, bootstrapFileName, EnrollmentFileName, tenantRebindFileName}
	if keepKey {
		secrets = secrets[1:]
		// The key to keep is the recorded one; its file may still be the staged
		// copy. While that is not settled the copy stays: it may be the only one.
		if !m.installedKeyIsRecordedLocked() {
			if err := m.finishSwapLocked(); err != nil {
				failure = err
				secrets = slices.DeleteFunc(secrets, func(name string) bool { return name == nextKeyName })
			}
		}
	}
	for _, name := range secrets {
		if err := wipeRootedSecretFile(m.root, name); err != nil {
			failure = errors.Join(failure, err)
		}
	}
	for _, path := range enrollmentPaths {
		if path == "" {
			continue
		}
		var err error
		if leaf, inside := m.custodyLeaf(path); inside {
			err = wipeRootedSecretFile(m.root, leaf)
		} else {
			err = wipeSecretFile(path)
		}
		if err != nil {
			failure = errors.Join(failure, err)
		}
	}
	m.rec.State, m.rec.Reason = StateRevoked, ReasonDecommissioned
	m.rec.AttemptID, m.rec.EnrollmentAttemptID, m.rec.KeySuccession, m.rec.PendingSuccession = "", "", nil, ""
	if !keepKey {
		m.key = nil
		m.rec.KeyThumbprint = ""
	}
	return errors.Join(failure, m.saveLocked())
}

// BeginAttempt starts a redemption attempt: a fresh non-secret attempt id is
// persisted with the redeeming state before any network call is made.
func (m *Manager) BeginAttempt() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("create enrollment attempt id: %w", err)
	}
	attempt := base64.RawURLEncoding.EncodeToString(raw[:])
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rec.State, m.rec.AttemptID, m.rec.Reason, m.rec.EnrollmentAttemptID = StateRedeeming, attempt, "", ""
	m.rec.KeySuccession, m.rec.PendingSuccession = nil, ""
	return attempt, m.saveLocked()
}

// MarkEnrollmentPersisted records that the response of attempt is on disk.
func (m *Manager) MarkEnrollmentPersisted(attempt string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rec.EnrollmentAttemptID = attempt
	return m.saveLocked()
}

// EnsureKey loads the identity key or creates it on first use. A missing key
// for an identity that was bound is reported as ErrKeyLost (and the state
// becomes recovery-needed): a new key cannot replace a confirmed binding.
func (m *Manager) EnsureKey() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.key != nil {
		return nil
	}
	data, err := privatefs.ReadFile(m.root, keyFileName)
	switch {
	case err == nil:
		key, decodeErr := guardidentity.DecodePrivateKeyPEM(data)
		if decodeErr != nil {
			return decodeErr
		}
		return m.settleKeyLocked(key)
	case !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("read kombify Guard identity key: %w", err)
	}
	if _, staged, err := m.stagedLocked(); err != nil || (staged != nil && m.recordNamesLocked(staged)) {
		// The committed key only has to move into place.
		if err != nil {
			return err
		}
		return m.finishSwapLocked()
	}
	lost := m.rec.State == StateBound && m.rec.KeyThumbprint != ""
	key, err := guardidentity.GenerateKey()
	if err != nil {
		return err
	}
	pemBytes, err := guardidentity.EncodePrivateKeyPEM(key)
	if err != nil {
		return err
	}
	if err := privatefs.Replace(m.root, keyFileName, pemBytes, 0o600); err != nil {
		return err
	}
	m.key = key
	if err := m.recordKeyLocked(key, m.now()); err != nil {
		return err
	}
	if lost {
		m.rec.State, m.rec.Reason = StateRecoveryNeeded, "identity_key_lost"
		if saveErr := m.saveLocked(); saveErr != nil {
			return saveErr
		}
		return ErrKeyLost
	}
	return nil
}

// settleKeyLocked loads the installed key and brings record and key files
// together after a crash. A committed rotation is one whose record already names
// the staged key: only then is the switch finished here.
func (m *Manager) settleKeyLocked(installed ed25519.PrivateKey) error {
	m.key = installed
	current, err := guardidentity.PublicJWK(installed).Thumbprint()
	if err != nil {
		return err
	}
	if m.rec.KeyThumbprint == current {
		// A staged key that cannot be read stops the next rotation, not this key.
		return nil
	}
	_, staged, err := m.stagedLocked()
	if err != nil {
		m.key = nil
		return fmt.Errorf("the identity key is not the recorded one: %w", err)
	}
	if staged != nil && m.recordNamesLocked(staged) {
		if err := m.finishSwapLocked(); m.key == nil || !m.recordNamesLocked(m.key) {
			return err
		}
		return nil
	}
	if m.rec.KeyThumbprint != "" {
		// Another key was put here; the renewals on record are not its history.
		m.rec.KeySuccession, m.rec.PendingSuccession = nil, ""
	}
	return m.recordKeyLocked(installed, m.fileModTime(keyFileName))
}

// stagedLocked reads the staged key; nil when there is none. The control plane
// may already hold a staged key, so one that cannot be read is an error and is
// never taken for a missing one or replaced.
func (m *Manager) stagedLocked() ([]byte, ed25519.PrivateKey, error) {
	data, err := privatefs.ReadFile(m.root, nextKeyName)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("read the staged kombify Guard identity key: %w", err)
	}
	key, err := guardidentity.DecodePrivateKeyPEM(data)
	if err != nil {
		return nil, nil, fmt.Errorf("read the staged kombify Guard identity key: %w", err)
	}
	return data, key, nil
}

// installedKeyIsRecordedLocked reads the key file itself, not the key in memory.
func (m *Manager) installedKeyIsRecordedLocked() bool {
	data, err := privatefs.ReadFile(m.root, keyFileName)
	if err != nil {
		return false
	}
	key, err := guardidentity.DecodePrivateKeyPEM(data)
	return err == nil && m.recordNamesLocked(key)
}

func (m *Manager) recordNamesLocked(key ed25519.PrivateKey) bool {
	thumbprint, err := guardidentity.PublicJWK(key).Thumbprint()
	return err == nil && thumbprint == m.rec.KeyThumbprint
}

// FinishSwap completes the file part of a committed rotation. The record names
// the current key and the process already uses it; this only brings the key
// files in line and may be repeated until it succeeds.
func (m *Manager) FinishSwap() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.finishSwapLocked()
}

func (m *Manager) finishSwapLocked() error {
	if err := wipeRootedSecretFile(m.root, spentKeyName); err != nil {
		return err
	}
	data, staged, err := m.stagedLocked()
	if err != nil || staged == nil || !m.recordNamesLocked(staged) {
		return err
	}
	m.key = staged
	if err := privatefs.Replace(m.root, keyFileName, data, 0o600); err != nil {
		return fmt.Errorf("install the renewed kombify Guard identity key: %w", err)
	}
	if err := m.root.Rename(nextKeyName, spentKeyName); err != nil {
		return err
	}
	return wipeRootedSecretFile(m.root, spentKeyName)
}

func (m *Manager) fileModTime(name string) time.Time {
	if info, err := m.root.Stat(name); err == nil {
		return info.ModTime().UTC()
	}
	return m.now()
}

func (m *Manager) recordKeyLocked(key ed25519.PrivateKey, created time.Time) error {
	thumbprint, err := guardidentity.PublicJWK(key).Thumbprint()
	if err != nil {
		return err
	}
	m.rec.KeyThumbprint, m.rec.KeyCreatedAt = thumbprint, created.UTC()
	return m.saveLocked()
}

// Key returns the loaded identity key; EnsureKey must have succeeded.
func (m *Manager) Key() ed25519.PrivateKey {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.key
}

// KeyAge reports how long the current key has existed.
func (m *Manager) KeyAge() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rec.KeyCreatedAt.IsZero() {
		return 0
	}
	return m.now().Sub(m.rec.KeyCreatedAt)
}

// StageRotation creates the next key and persists it beside the current one,
// so a crash between the control plane accepting the rotation and the local
// switch can be completed on the next start.
func (m *Manager) StageRotation() (ed25519.PrivateKey, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, key, err := m.stagedLocked(); err != nil || key != nil {
		return key, err
	}
	key, err := guardidentity.GenerateKey()
	if err != nil {
		return nil, err
	}
	pemBytes, err := guardidentity.EncodePrivateKeyPEM(key)
	if err != nil {
		return nil, err
	}
	return key, privatefs.Replace(m.root, nextKeyName, pemBytes, 0o600)
}

// PendingRotation returns a staged key that has not been committed, nil when
// there is none.
func (m *Manager) PendingRotation() (ed25519.PrivateKey, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, key, err := m.stagedLocked()
	if err != nil || key == nil || m.recordNamesLocked(key) {
		return nil, err
	}
	return key, nil
}

// StateSuccession lets the current key hand over to the staged key next within
// one enrollment and records the statement before it is sent, so a commit in a
// later process keeps exactly what the control plane accepted.
func (m *Manager) StateSuccession(next ed25519.PrivateKey, continuity guardidentity.KeyContinuity) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	statement := ""
	if continuity.State == guardidentity.ContinuityRequired {
		thumbprint, err := guardidentity.PublicJWK(next).Thumbprint()
		if err != nil {
			return "", err
		}
		if statement, err = guardidentity.SignKeySuccession(m.key, thumbprint, continuity.SuccessionScope, m.now()); err != nil {
			return "", err
		}
	}
	m.rec.PendingSuccession = statement
	return statement, m.saveLocked()
}

// CommitRotation makes the staged key the identity key once the control plane
// holds it. One write of the record names the new key, its age and the statement
// of the old key, and from then on the process uses the new key. The key files
// follow; FinishSwap repeats that, also after a crash.
func (m *Manager) CommitRotation() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, key, err := m.stagedLocked()
	if err != nil {
		return err
	}
	if key == nil {
		return errors.New("no staged identity key")
	}
	thumbprint, err := guardidentity.PublicJWK(key).Thumbprint()
	if err != nil {
		return err
	}
	if m.rec.KeyThumbprint != thumbprint {
		before := m.rec
		m.rec.KeySuccession = nil
		if m.rec.PendingSuccession != "" {
			kept := before.KeySuccession[max(0, len(before.KeySuccession)-guardidentity.MaxKeySuccessions+1):]
			m.rec.KeySuccession = append(append([]string(nil), kept...), m.rec.PendingSuccession)
		}
		m.rec.PendingSuccession = ""
		if err := m.recordKeyLocked(key, m.now()); err != nil {
			m.rec = before
			return err
		}
	}
	// The record names this key now; it is in use whatever happens to its files.
	m.key = key
	return m.finishSwapLocked()
}
