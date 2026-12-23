package vmlease

import (
	"fmt"
	"regexp"
)

const (
	MetadataRunID  = "managed_run_id"
	MetadataRunTTL = "managed_run_ttl_seconds"
	// MetadataHomeRestoreID names the restore that ordered the server. Only a
	// restore sets it, and nothing else takes a server for one of its own.
	MetadataHomeRestoreID = "home_restore_id"
)

// RunLifetime is an owner's irreversible limit on a new managed server's life.
// The admission transaction starts the clock; retries never extend it.
type RunLifetime struct {
	RunID      string `json:"run_id"`
	TTLSeconds int    `json:"ttl_seconds"`
}

var runIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{7,127}$`)

func (r RunLifetime) Validate() error {
	if !runIDPattern.MatchString(r.RunID) || r.TTLSeconds < 300 || r.TTLSeconds > 14400 {
		return fmt.Errorf("run_lifetime requires a bounded run_id and ttl_seconds from 300 to 14400")
	}
	return nil
}
