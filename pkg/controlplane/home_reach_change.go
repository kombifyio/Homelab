package controlplane

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"
)

// homeReachChangeKey holds the last change of where a home is reached (only at
// home, or at its own address too) beside the stored StackSpec.
const homeReachChangeKey = "home_reach_change"

// ErrHomeReachOpen refuses every other change of a stack while its address
// changes. It is a conflict: the server holds the setup of the change, and
// nothing else may replace the stored one until the change is finished or taken
// back.
var ErrHomeReachOpen = fmt.Errorf("%w: the change of this home's address is not finished", ErrConflict)

// HomeReachChange is the last change of where a home is reached. While it is
// open it holds every other change back, and it stays open until the server
// proved that it is finished or taken back.
type HomeReachChange struct {
	// ID names this try; only its job writes the record.
	ID    string `json:"id"`
	JobID string `json:"job_id,omitempty"`
	// ServerID is the server the change runs on.
	ServerID string `json:"server_id,omitempty"`
	// Target is where the home is to be reached: away or home.
	Target string `json:"target"`
	// From is where it was reached before the first try.
	From string `json:"from,omitempty"`
	// Addresses are those the stored StackSpec named since then.
	Addresses []string `json:"addresses,omitempty"`
	State     string   `json:"state"`
	Reason    string   `json:"reason_code,omitempty"`
	Open      bool     `json:"open,omitempty"`
	// Before is the state the last ended try left an open change in; "" for the
	// first one.
	Before    string    `json:"before,omitempty"`
	StartedAt time.Time `json:"started_at"`
	EndedAt   time.Time `json:"ended_at,omitzero"`
	// MovedAt is when the stored StackSpec last got another address. A job from
	// before it carries the old one.
	MovedAt time.Time `json:"moved_at,omitzero"`
}

// TakesBack reports whether bringing the home to target gives this change up.
func (c *HomeReachChange) TakesBack(target string) bool {
	return c != nil && c.Open && c.From != "" && target == c.From
}

// HomeReachWrite writes the record of a change. Replaces is the ID of the
// record it was read from, "" when there was none; without a Change the record
// is removed.
type HomeReachWrite struct {
	Replaces string
	Change   *HomeReachChange
}

// HomeReachChangeOf returns the last change of where a home is reached, nil
// when there was none.
func HomeReachChangeOf(config map[string]any) (*HomeReachChange, error) {
	if config[homeReachChangeKey] == nil {
		return nil, nil
	}
	encoded, err := json.Marshal(config[homeReachChangeKey])
	if err != nil {
		return nil, err
	}
	var change HomeReachChange
	if err := json.Unmarshal(encoded, &change); err != nil {
		return nil, err
	}
	return &change, nil
}

// RequireNoOpenChange refuses a change made from the stored StackSpec while
// another change is unfinished or a rollback left that StackSpec undecided.
func RequireNoOpenChange(config map[string]any) error {
	if err := RequireNoUnfinishedChange(config); err != nil {
		return err
	}
	return RequireDecidedRollback(config)
}

// RequireNoUnfinishedChange refuses a change of a stack while the owner's choice
// for refused settings waits or the home's address changes.
func RequireNoUnfinishedChange(config map[string]any) error {
	if err := RequireNoPendingSettlement(config); err != nil {
		return err
	}
	change, err := HomeReachChangeOf(config)
	if err == nil && change != nil && change.Open {
		err = ErrHomeReachOpen
	}
	return err
}

// keepHomeReachChange is the only writer of the record, inside the config
// compare-and-swap. A write that is not one of the change itself keeps the
// record and, while the change is open, may not change the StackSpec.
func keepHomeReachChange(stored, config map[string]any, write *HomeReachWrite) (map[string]any, error) {
	change, err := HomeReachChangeOf(stored)
	if err != nil {
		return nil, err
	}
	delete(config, homeReachChangeKey)
	if write != nil {
		if change == nil && write.Replaces != "" || change != nil && change.ID != write.Replaces {
			return nil, ErrConflict
		}
		if write.Change == nil {
			return config, nil
		}
		encoded, err := json.Marshal(write.Change)
		if err != nil {
			return nil, err
		}
		var document map[string]any
		if err := json.Unmarshal(encoded, &document); err != nil {
			return nil, err
		}
		config[homeReachChangeKey] = document
		return config, nil
	}
	if change == nil {
		return config, nil
	}
	config[homeReachChangeKey] = stored[homeReachChangeKey]
	if !change.Open {
		return config, nil
	}
	before, err := json.Marshal(stored["stack_spec_v2"])
	if err != nil {
		return nil, err
	}
	after, err := json.Marshal(config["stack_spec_v2"])
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(before, after) {
		return nil, ErrHomeReachOpen
	}
	return config, nil
}
