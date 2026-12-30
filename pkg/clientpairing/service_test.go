package clientpairing

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testTenant      = "tenant-home"
	testInstance    = "11111111-2222-4333-8444-555555555555"
	testFingerprint = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

var testNow = time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)

func TestRedeemIsOneTimeAndBindingScoped(t *testing.T) {
	now := testNow
	service, err := New(NewMemoryStore(), WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	envelope := issueTestEnvelope(t, service)

	wrongInstance := RedeemRequest{
		OneTimeCode: envelope.OneTimeCode, ExpectedTenantID: testTenant,
		InstanceID: "99999999-2222-4333-8444-555555555555", TLSFingerprintSHA256: testFingerprint,
	}
	if _, err := service.Redeem(context.Background(), wrongInstance); !errors.Is(err, ErrBindingMismatch) {
		t.Fatalf("wrong instance error = %v", err)
	}
	wrongFingerprint := RedeemRequest{
		OneTimeCode: envelope.OneTimeCode, ExpectedTenantID: testTenant,
		InstanceID: testInstance, TLSFingerprintSHA256: "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789",
	}
	if _, err := service.Redeem(context.Background(), wrongFingerprint); !errors.Is(err, ErrBindingMismatch) {
		t.Fatalf("wrong fingerprint error = %v", err)
	}
	wrongTenant := RedeemRequest{
		OneTimeCode: envelope.OneTimeCode, ExpectedTenantID: "another-tenant",
		InstanceID: testInstance, TLSFingerprintSHA256: testFingerprint,
	}
	if _, err := service.Redeem(context.Background(), wrongTenant); !errors.Is(err, ErrBindingMismatch) {
		t.Fatalf("wrong tenant error = %v", err)
	}

	redeemed, err := service.Redeem(context.Background(), RedeemRequest{
		OneTimeCode: envelope.OneTimeCode, ExpectedTenantID: testTenant,
		InstanceID: testInstance, TLSFingerprintSHA256: testFingerprint,
	})
	if err != nil {
		t.Fatal(err)
	}
	if redeemed.ConsumedAt == nil || *redeemed.ConsumedAt != now {
		t.Fatalf("redeemed = %#v", redeemed)
	}
	if _, err := service.Redeem(context.Background(), RedeemRequest{
		OneTimeCode: envelope.OneTimeCode, ExpectedTenantID: testTenant,
		InstanceID: testInstance, TLSFingerprintSHA256: testFingerprint,
	}); !errors.Is(err, ErrAlreadyConsumed) {
		t.Fatalf("replay error = %v", err)
	}
}

func TestRedeemRejectsExpiredCode(t *testing.T) {
	now := testNow
	service, err := New(NewMemoryStore(), WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	envelope := issueTestEnvelope(t, service)
	now = envelope.ExpiresAt
	_, err = service.Redeem(context.Background(), RedeemRequest{
		OneTimeCode: envelope.OneTimeCode, ExpectedTenantID: testTenant,
		InstanceID: testInstance, TLSFingerprintSHA256: testFingerprint,
	})
	if !errors.Is(err, ErrExpired) {
		t.Fatalf("expiry error = %v", err)
	}
}

func TestConcurrentRedeemHasExactlyOneSuccess(t *testing.T) {
	service, err := New(NewMemoryStore(), WithClock(func() time.Time { return testNow }))
	if err != nil {
		t.Fatal(err)
	}
	envelope := issueTestEnvelope(t, service)
	request := RedeemRequest{
		OneTimeCode: envelope.OneTimeCode, ExpectedTenantID: testTenant,
		InstanceID: testInstance, TLSFingerprintSHA256: testFingerprint,
	}

	const workers = 32
	var successes atomic.Int32
	var replays atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := service.Redeem(context.Background(), request)
			switch {
			case err == nil:
				successes.Add(1)
			case errors.Is(err, ErrAlreadyConsumed):
				replays.Add(1)
			default:
				t.Errorf("unexpected redeem error: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()
	if successes.Load() != 1 || replays.Load() != workers-1 {
		t.Fatalf("successes=%d replays=%d", successes.Load(), replays.Load())
	}
}

func issueTestEnvelope(t *testing.T, service *Service) Envelope {
	t.Helper()
	envelope, err := service.Issue(context.Background(), IssueRequest{
		TenantID: testTenant, InstanceID: testInstance, IssuedBySubjectID: "owner-1",
		Endpoint: "https://homelab.home.example" + RedeemPath, TLSFingerprintSHA256: testFingerprint,
	})
	if err != nil {
		t.Fatal(err)
	}
	return envelope
}
