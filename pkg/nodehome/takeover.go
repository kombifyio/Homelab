package nodehome

import "strings"

// TakeoverConfigKey is the stack-config key of the record below.
const TakeoverConfigKey = "home_takeover"

// States of a takeover.
const (
	// TakeoverJoining: the owner confirmed the home and Homelab has not yet
	// applied and checked it.
	TakeoverJoining = "joining"
	// TakeoverJoined: the home runs under Homelab management.
	TakeoverJoined = "joined"
)

// Takeover is what the owner confirmed for a home they installed themselves,
// and how far Homelab got with it. The home is managed only once State is
// joined; the job that works on it is JobID.
type Takeover struct {
	State string
	// Workspace, InstanceID and Version are the home as the owner saw and
	// confirmed it.
	Workspace  string
	InstanceID string
	Version    string
	// WorkerID is the server the confirmation was given for.
	WorkerID    string
	ConfirmedAt string
	JobID       string
}

// Map is the persisted wire form.
func (t Takeover) Map() map[string]any {
	return map[string]any{
		"state": t.State, "workspace": t.Workspace, "instance_id": t.InstanceID, "version": t.Version,
		"worker_id": t.WorkerID, "confirmed_at": t.ConfirmedAt, "job_id": t.JobID,
	}
}

// StackTakeover reads the record of a stack. ok is false for a stack Homelab
// installed itself. A record in any other state than joined counts as
// joining, so a damaged one never opens the home for management.
func StackTakeover(config map[string]any) (Takeover, bool) {
	raw, exists := config[TakeoverConfigKey]
	if !exists || raw == nil {
		return Takeover{}, false
	}
	values, _ := raw.(map[string]any)
	text := func(key string) string {
		value, _ := values[key].(string)
		return strings.TrimSpace(value)
	}
	record := Takeover{
		State: text("state"), Workspace: text("workspace"), InstanceID: text("instance_id"), Version: text("version"),
		WorkerID: text("worker_id"), ConfirmedAt: text("confirmed_at"), JobID: text("job_id"),
	}
	if record.State != TakeoverJoined {
		record.State = TakeoverJoining
	}
	return record, true
}
