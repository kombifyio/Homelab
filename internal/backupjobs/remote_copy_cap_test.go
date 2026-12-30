package backupjobs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/kombifyio/homelab/pkg/backupstore"
	"github.com/kombifyio/homelab/pkg/jobs"
)

const (
	proBetaCapBytes    int64 = 200_000_000_000
	proRegularCapBytes int64 = 500_000_000_000
)

type stubFeatures struct {
	enabled map[string]bool
	err     error
}

func (s stubFeatures) IsEnabled(_ context.Context, featureKey, _ string) (bool, error) {
	if s.err != nil {
		return false, s.err
	}
	return s.enabled[featureKey], nil
}

type stubUsageReader struct {
	usage backupstore.StoredUsage
	err   error
	calls int
}

func (s *stubUsageReader) Usage(_ context.Context, _, _, _ string) (backupstore.StoredUsage, error) {
	s.calls++
	if s.err != nil {
		return backupstore.StoredUsage{}, s.err
	}
	return s.usage, nil
}

type stubCapReader struct {
	maxBytes int64
	err      error
}

func (s stubCapReader) MaxBytes(_ context.Context, _, _, _ string) (int64, error) {
	if s.err != nil {
		return 0, s.err
	}
	return s.maxBytes, nil
}

func TestAdmissionRemoteCopyCapEnforcement(t *testing.T) {
	allFeatures := stubFeatures{enabled: map[string]bool{
		"homelab.backup.config":  true,
		"homelab.backup.content": true,
	}}
	req := jobs.BackupAdmissionRequest{
		TenantID:       "org_Kombify",
		StackID:        "stack-pro-1",
		UserID:         "auth0|owner-a",
		IncludeContent: true,
	}

	t.Run("allows Pro Beta backup strictly below 200 GB cap", func(t *testing.T) {
		usage := &stubUsageReader{usage: backupstore.StoredUsage{StoredBytes: proBetaCapBytes - 1}}
		gate, err := NewAdmission(AdmissionConfig{
			Features: allFeatures,
			Usage:    usage,
			Caps:     stubCapReader{maxBytes: proBetaCapBytes},
		})
		if err != nil {
			t.Fatalf("NewAdmission: %v", err)
		}
		decision, err := gate(context.Background(), req)
		if err != nil {
			t.Fatalf("gate returned error: %v", err)
		}
		if decision.Denied {
			t.Fatalf("expected admission below 200 GB cap, got denied=%+v", decision.Details)
		}
		if usage.calls != 1 {
			t.Fatalf("usage calls = %d, want 1", usage.calls)
		}
	})

	t.Run("denies Pro Beta backup at and above 200 GB cap with guidance", func(t *testing.T) {
		for _, storedBytes := range []int64{proBetaCapBytes, proBetaCapBytes + 12_345_678} {
			usage := &stubUsageReader{usage: backupstore.StoredUsage{StoredBytes: storedBytes}}
			gate, err := NewAdmission(AdmissionConfig{
				Features: allFeatures,
				Usage:    usage,
				Caps:     stubCapReader{maxBytes: proBetaCapBytes},
			})
			if err != nil {
				t.Fatalf("NewAdmission: %v", err)
			}
			decision, err := gate(context.Background(), req)
			if err != nil {
				t.Fatalf("gate returned error: %v", err)
			}
			if !decision.Denied {
				t.Fatalf("storedBytes=%d: expected denial at/above 200 GB cap", storedBytes)
			}
			if got := decision.Details["reason_code"]; got != DenialRemoteCopyCapExceeded {
				t.Fatalf("reason_code = %v, want %q", got, DenialRemoteCopyCapExceeded)
			}
			if got := decision.Details["max_bytes"]; got != proBetaCapBytes {
				t.Fatalf("max_bytes = %v, want %d", got, proBetaCapBytes)
			}
			if got := decision.Details["stored_bytes"]; got != storedBytes {
				t.Fatalf("stored_bytes = %v, want %d", got, storedBytes)
			}
			guidance, ok := decision.Details["guidance"].(map[string]any)
			if !ok || !strings.Contains(fmt.Sprint(guidance["body"]), "200 GB") {
				t.Fatalf("expected actionable 200 GB guidance, got %+v", decision.Details["guidance"])
			}
		}
	})

	t.Run("allows 250 GB under Pro regular 500 GB cap and denies at 500 GB", func(t *testing.T) {
		belowGate, err := NewAdmission(AdmissionConfig{
			Features: allFeatures,
			Usage:    &stubUsageReader{usage: backupstore.StoredUsage{StoredBytes: 250_000_000_000}},
			Caps:     stubCapReader{maxBytes: proRegularCapBytes},
		})
		if err != nil {
			t.Fatalf("NewAdmission: %v", err)
		}
		decision, err := belowGate(context.Background(), req)
		if err != nil || decision.Denied {
			t.Fatalf("expected 250 GB allowed under 500 GB cap, got decision=%+v err=%v", decision, err)
		}

		atCapGate, err := NewAdmission(AdmissionConfig{
			Features: allFeatures,
			Usage:    &stubUsageReader{usage: backupstore.StoredUsage{StoredBytes: proRegularCapBytes}},
			Caps:     stubCapReader{maxBytes: proRegularCapBytes},
		})
		if err != nil {
			t.Fatalf("NewAdmission: %v", err)
		}
		decision, err = atCapGate(context.Background(), req)
		if err != nil {
			t.Fatalf("atCapGate returned error: %v", err)
		}
		if !decision.Denied || decision.Details["reason_code"] != DenialRemoteCopyCapExceeded {
			t.Fatalf("expected denial at 500 GB cap, got %+v", decision)
		}
		guidance, _ := decision.Details["guidance"].(map[string]any)
		if !strings.Contains(fmt.Sprint(guidance["body"]), "500 GB") {
			t.Fatalf("expected 500 GB guidance, got %+v", guidance)
		}
	})

	t.Run("allows initial backup when store custody does not exist yet", func(t *testing.T) {
		usage := &stubUsageReader{err: fmt.Errorf("managed backup usage custody is unavailable: %w", backupstore.ErrCustodyNotFound)}
		gate, err := NewAdmission(AdmissionConfig{
			Features: allFeatures,
			Usage:    usage,
			Caps:     stubCapReader{maxBytes: proBetaCapBytes},
		})
		if err != nil {
			t.Fatalf("NewAdmission: %v", err)
		}
		decision, err := gate(context.Background(), req)
		if err != nil || decision.Denied {
			t.Fatalf("expected initial backup without existing store to be allowed, got decision=%+v err=%v", decision, err)
		}
	})

	t.Run("fails closed when cap is active and usage measurement fails", func(t *testing.T) {
		usage := &stubUsageReader{err: errors.New("r2 s3 list timeout")}
		gate, err := NewAdmission(AdmissionConfig{
			Features: allFeatures,
			Usage:    usage,
			Caps:     stubCapReader{maxBytes: proBetaCapBytes},
		})
		if err != nil {
			t.Fatalf("NewAdmission: %v", err)
		}
		decision, err := gate(context.Background(), req)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !decision.Denied || decision.Details["reason_code"] != DenialRemoteCopyUsageUnavailable {
			t.Fatalf("expected fail-closed %q, got %+v", DenialRemoteCopyUsageUnavailable, decision)
		}
	})

	t.Run("fails closed when cap is active and usage reader is nil", func(t *testing.T) {
		decision, denied := enforceRemoteCopyCap(context.Background(), nil, req.TenantID, req.StackID, req.NodeRef, proBetaCapBytes)
		if !denied || !decision.Denied || decision.Details["reason_code"] != DenialRemoteCopyUsageUnavailable {
			t.Fatalf("expected fail-closed %q for nil usage reader, got denied=%t decision=%+v", DenialRemoteCopyUsageUnavailable, denied, decision)
		}
	})

	t.Run("fails closed when persisted cap cannot be read", func(t *testing.T) {
		capErr := errors.New("database unavailable")
		gate, err := NewAdmission(AdmissionConfig{
			Features: allFeatures,
			Usage:    &stubUsageReader{},
			Caps:     stubCapReader{err: capErr},
		})
		if err != nil {
			t.Fatalf("NewAdmission: %v", err)
		}
		decision, err := gate(context.Background(), req)
		if !errors.Is(err, capErr) {
			t.Fatalf("err = %v, want %v", err, capErr)
		}
		if !decision.Denied || decision.Details["reason_code"] != DenialRemoteCopyCapUnavailable {
			t.Fatalf("expected fail-closed %q, got %+v", DenialRemoteCopyCapUnavailable, decision)
		}
	})

	t.Run("preserves uncapped retention-limited behavior when max_bytes is unset", func(t *testing.T) {
		// Uncapped plan with high stored bytes
		gateHigh, err := NewAdmission(AdmissionConfig{
			Features: allFeatures,
			Usage:    &stubUsageReader{usage: backupstore.StoredUsage{StoredBytes: 900_000_000_000}},
			Caps:     stubCapReader{maxBytes: 0},
		})
		if err != nil {
			t.Fatalf("NewAdmission: %v", err)
		}
		decision, err := gateHigh(context.Background(), req)
		if err != nil || decision.Denied {
			t.Fatalf("expected uncapped plan allowed at 900 GB, got decision=%+v err=%v", decision, err)
		}

		// Uncapped plan when meter is unavailable
		gateUnreadable, err := NewAdmission(AdmissionConfig{
			Features: allFeatures,
			Usage:    &stubUsageReader{err: errors.New("meter unreachable")},
			Caps:     stubCapReader{maxBytes: 0},
		})
		if err != nil {
			t.Fatalf("NewAdmission: %v", err)
		}
		decision, err = gateUnreadable(context.Background(), req)
		if err != nil || decision.Denied {
			t.Fatalf("expected uncapped plan allowed when meter fails, got decision=%+v err=%v", decision, err)
		}
	})
}
