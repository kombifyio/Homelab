package guardexec

import (
	"time"

	"github.com/kombifyio/homelab/pkg/guardbinding"
)

// TerminalAdmission is the authority check of a container terminal session at
// the privileged boundary. It decides from the request and from what root holds
// on this host (the pinned binding keys, the root-captured Guard identity, the
// replay record, the recovery state and the host switch); nothing the daemon
// says about itself counts. It performs no container check and starts nothing:
// the terminal executor runs the container rule after Admit and claims the
// command ID with Claim only once every refusal is behind it.
type TerminalAdmission struct {
	// Pins returns the binding keys this host pinned at pairing.
	Pins func() ([]guardbinding.PinnedKey, error)
	// GuardIdentity returns the server and worker root captured with the pins.
	GuardIdentity func() (guardbinding.GuardIdentity, error)
	// Replay makes one command ID runnable at most once.
	Replay ReplayStore
	// DenyMutations is true after a failed update left no admissible fallback.
	DenyMutations func() bool
	// SwitchOn reports the root-owned host switch
	// (HOMELAB_GUARD_EXECUTOR_TERMINAL is not 0).
	SwitchOn func() bool
	Now      func() time.Time
}

func (a TerminalAdmission) now() time.Time {
	if a.Now != nil {
		return a.Now().UTC()
	}
	return time.Now().UTC()
}

// Admit runs the authority steps of a terminal session in the documented
// order and returns the decoded intent. Every nil hook refuses.
func (a TerminalAdmission) Admit(params TerminalSessionParams) (guardbinding.TerminalIntent, *Denial) {
	var none guardbinding.TerminalIntent
	if a.SwitchOn == nil || !a.SwitchOn() {
		return none, deny(CodeTerminalOff, "terminal access is turned off on this host")
	}
	if a.DenyMutations == nil || a.DenyMutations() {
		return none, deny(CodeRecoveryNeeded, "a failed update left no admissible fallback; recover kombify Guard on this host")
	}
	intent, denial := admitTerminalShape(params)
	if denial != nil {
		return none, denial
	}
	if denial := a.admitTerminalSigner(params.Binding, intent); denial != nil {
		return none, denial
	}
	if denial := admitTerminalTime(params.Binding, intent, a.now()); denial != nil {
		return none, denial
	}
	return intent, nil
}

// admitTerminalShape decodes the intent and ties the binding to it: the
// digest, the operation, the contract and the session's command ID.
func admitTerminalShape(params TerminalSessionParams) (guardbinding.TerminalIntent, *Denial) {
	intent, err := guardbinding.DecodeTerminalIntent(params.Intent)
	if err != nil {
		return intent, deny(CodeInvalidRequest, "%v", err)
	}
	binding := params.Binding
	digest, err := guardbinding.CanonicalDigest(params.Intent)
	if err != nil || digest != binding.PayloadDigest {
		return intent, deny(CodeBindingMismatch, "the intent does not match the digest it was admitted under")
	}
	if binding.Operation != guardbinding.TerminalSessionOperation || binding.ContractVersion != guardbinding.ContractVersion ||
		binding.CommandID != guardbinding.TerminalCommandID(intent.SessionID) {
		return intent, deny(CodeBindingMismatch, "the binding does not name this terminal session")
	}
	return intent, nil
}

// admitTerminalSigner checks who signed and for whom: a pinned key, the
// root-captured server and worker, the current credential generation.
func (a TerminalAdmission) admitTerminalSigner(binding guardbinding.Binding, intent guardbinding.TerminalIntent) *Denial {
	if a.Pins == nil {
		return deny(CodeUnavailable, "the terminal executor has no pinned binding keys")
	}
	pins, err := a.Pins()
	if err != nil {
		return deny(CodeUnavailable, "the terminal executor cannot read its pinned binding keys: %v", err)
	}
	if len(pins) == 0 {
		return deny(CodeBindingMismatch, "this host pinned no binding signing key; re-pair kombify Guard before opening terminals")
	}
	if denial := binding.VerifySignature(pins); denial != nil {
		return deny(CodeBindingMismatch, "%s", denial.Message)
	}
	if a.GuardIdentity == nil {
		return deny(CodeUnavailable, "the terminal executor has no Guard identity record")
	}
	identity, err := a.GuardIdentity()
	if err != nil || !identity.Valid() {
		return deny(CodeBindingMismatch, "this host holds no root-captured Guard identity; re-pair kombify Guard")
	}
	if identity.ServerID != binding.ServerID || identity.WorkerID != binding.WorkerID ||
		identity.ServerID != intent.ServerID || identity.WorkerID != intent.WorkerID {
		return deny(CodeBindingMismatch, "the terminal session is addressed to another server or worker")
	}
	if binding.WorkerGeneration < 0 || binding.WorkerGeneration != binding.CurrentGeneration {
		return deny(CodeBindingMismatch, "the binding is not for the current worker credential generation")
	}
	return nil
}

// admitTerminalTime judges the window against this host's clock: issued no
// more than the skew in the future, a window of at most five minutes that has
// not passed, and a session end after the issue and at most an hour after it.
func admitTerminalTime(binding guardbinding.Binding, intent guardbinding.TerminalIntent, now time.Time) *Denial {
	expires := binding.AuthorityExpiresAt.UTC()
	issued := intent.IssuedAt.UTC()
	if issued.After(now.Add(guardbinding.TerminalClockSkew)) || !issued.Before(expires) ||
		expires.Sub(issued) > guardbinding.TerminalMaxOpenWindow {
		return deny(CodeBindingMismatch, "the terminal authority window is not admissible")
	}
	if !now.Before(expires) {
		return deny(CodeAuthorityExpired, "the authority to open this terminal expired")
	}
	notAfter := intent.NotAfter.UTC()
	if !now.Before(notAfter) || !issued.Before(notAfter) || notAfter.Sub(issued) > guardbinding.TerminalMaxSession {
		return deny(CodeBindingMismatch, "the terminal session end is not admissible")
	}
	return nil
}

// Claim records the session's command ID in the replay record. It is the last
// step before any effect: a refused open does not burn its ID, and an ID that
// was ever claimed is refused for good.
func (a TerminalAdmission) Claim(intent guardbinding.TerminalIntent) *Denial {
	if a.Replay == nil {
		return deny(CodeUnavailable, "the terminal executor has no replay record")
	}
	fresh, err := a.Replay.Claim(guardbinding.TerminalCommandID(intent.SessionID))
	if err != nil {
		return deny(CodeUnavailable, "the terminal executor cannot record the session: %v", err)
	}
	if !fresh {
		return deny(CodeReplayed, "terminal session %s was already admitted on this host", intent.SessionID)
	}
	return nil
}

// SessionDeadline is when an admitted session ends at the latest: the intent's
// not-after or the maximum session length from the open, whichever is first.
func SessionDeadline(intent guardbinding.TerminalIntent, opened time.Time) time.Time {
	limit := opened.Add(guardbinding.TerminalMaxSession)
	if intent.NotAfter.Before(limit) {
		return intent.NotAfter
	}
	return limit
}
