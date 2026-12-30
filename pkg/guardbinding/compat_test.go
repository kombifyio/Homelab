package guardbinding

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

// contractVectors is the frozen G01 vector file shared by the control-plane
// and Guard sides of the binding contract.
type contractVectors struct {
	CommandRaw  string          `json:"command_raw"`
	BaseBinding json.RawMessage `json:"base_binding"`
	Expectation struct {
		TenantID          string `json:"tenant_id"`
		WorkerID          string `json:"worker_id"`
		ServerID          string `json:"server_id"`
		HighestGeneration int64  `json:"highest_generation"`
	} `json:"guard_expectation"`
	Now       time.Time `json:"now"`
	Admission []struct {
		Name      string         `json:"name"`
		Raw       string         `json:"raw"`
		Operation string         `json:"operation"`
		Binding   map[string]any `json:"binding"`
		Known     bool           `json:"known"`
		Now       *time.Time     `json:"now"`
		Deny      string         `json:"deny"`
	} `json:"admission"`
	MixedVersion []struct {
		Name         string   `json:"name"`
		Capabilities []string `json:"capabilities"`
		Deny         string   `json:"deny"`
	} `json:"mixed_version"`
	Reports []struct {
		Name   string                  `json:"name"`
		Report ResultReport            `json:"report"`
		Result *agentpb.StackKitResult `json:"result"`
		Deny   string                  `json:"deny"`
	} `json:"reports"`
	Revisions []struct {
		Name   string `json:"name"`
		Stored struct {
			State              string    `json:"state"`
			Revision           int64     `json:"revision"`
			Digest             string    `json:"digest"`
			SameRevisionDigest string    `json:"same_revision_digest"`
			DispatchGeneration int64     `json:"dispatch_generation"`
			AuthorityExpiresAt time.Time `json:"authority_expires_at"`
		} `json:"stored"`
		Submission struct {
			Report     ResultReport `json:"report"`
			Generation int64        `json:"generation"`
			StartedAt  time.Time    `json:"started_at"`
		} `json:"submission"`
		Duplicate bool   `json:"duplicate"`
		Deny      string `json:"deny"`
	} `json:"revisions"`
}

func loadVectors(t *testing.T) contractVectors {
	t.Helper()
	data, err := os.ReadFile("testdata/contract-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors contractVectors
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	return vectors
}

func code(denial *Denial) string {
	if denial == nil {
		return ""
	}
	return denial.Code
}

// A Guard admits exactly the bindings the contract admits: the valid exchange
// and a journaled recovery, and refuses every altered binding, payload,
// identity, generation, authority or contract version before any effect.
func TestGuardAdmitsOnlyContractBindings(t *testing.T) {
	vectors := loadVectors(t)
	for _, vector := range vectors.Admission {
		t.Run(vector.Name, func(t *testing.T) {
			fields := map[string]any{}
			if err := json.Unmarshal(vectors.BaseBinding, &fields); err != nil {
				t.Fatal(err)
			}
			for key, value := range vector.Binding {
				fields[key] = value
			}
			encoded, err := json.Marshal(fields)
			if err != nil {
				t.Fatal(err)
			}
			var binding Binding
			if err := json.Unmarshal(encoded, &binding); err != nil {
				t.Fatal(err)
			}
			raw, operation, now := vectors.CommandRaw, binding.Operation, vectors.Now
			if vector.Raw != "" {
				raw = vector.Raw
			}
			if vector.Operation != "" {
				operation = vector.Operation
			}
			if vector.Now != nil {
				now = *vector.Now
			}
			expect := Expectation{
				TenantID: vectors.Expectation.TenantID, WorkerID: vectors.Expectation.WorkerID, ServerID: vectors.Expectation.ServerID,
				HighestGeneration: vectors.Expectation.HighestGeneration, Known: vector.Known,
			}
			if got := code(binding.Validate([]byte(raw), operation, expect, now)); got != vector.Deny {
				t.Fatalf("admission = %q, want %q", got, vector.Deny)
			}
		})
	}
}
