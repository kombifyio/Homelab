package jobs

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"testing"

	"golang.org/x/crypto/ssh"
)

type fakeHostKeyPins struct {
	pins     map[string]string
	retired  map[string]string
	bindings map[string]RuntimeHostKeyBinding
	lookup   error
	pinned   int
}

func newFakeHostKeyPins() *fakeHostKeyPins {
	return &fakeHostKeyPins{pins: map[string]string{}, retired: map[string]string{}, bindings: map[string]RuntimeHostKeyBinding{}}
}

func (f *fakeHostKeyPins) LoadPins(context.Context) (map[string]string, error) {
	out := map[string]string{}
	for address, fingerprint := range f.pins {
		out[address] = fingerprint
	}
	return out, nil
}

func (f *fakeHostKeyPins) LookupPin(_ context.Context, address string) (string, bool, error) {
	if f.lookup != nil {
		return "", false, f.lookup
	}
	fingerprint, ok := f.pins[address]
	return fingerprint, ok, nil
}

func (f *fakeHostKeyPins) PinFirst(_ context.Context, address, fingerprint string, binding RuntimeHostKeyBinding) (string, error) {
	f.pinned++
	if held, ok := f.pins[address]; ok {
		return held, nil
	}
	f.pins[address], f.bindings[address] = fingerprint, binding
	return fingerprint, nil
}

func (f *fakeHostKeyPins) RetiredPins(_ context.Context, candidates map[string]string) (map[string]bool, error) {
	out := map[string]bool{}
	for address, fingerprint := range candidates {
		if f.retired[address] == fingerprint {
			out[address] = true
		}
	}
	return out, nil
}

func hostKey(t *testing.T) ssh.PublicKey {
	t.Helper()
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func TestRuntimeHostKeyChangedKeyFailsClosedWhilePinHolds(t *testing.T) {
	backend := newFakeHostKeyPins()
	store := NewRuntimeHostKeyStoreWithBackend("", backend)
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}
	first, second := hostKey(t), hostKey(t)
	leaseA := RuntimeHostKeyBinding{TenantID: "tenant", LeaseID: "lease-a"}
	if err := store.VerifyAndPin("203.0.113.5:22", first, leaseA); err != nil {
		t.Fatal(err)
	}
	if backend.bindings["203.0.113.5:22"] != leaseA {
		t.Fatalf("the first-contact pin must carry its lease: %+v", backend.bindings)
	}
	leaseB := RuntimeHostKeyBinding{TenantID: "tenant", LeaseID: "lease-b"}
	for name, verify := range map[string]func() error{
		"bootstrap":   func() error { return store.VerifyAndPin("203.0.113.5:22", second, leaseB) },
		"diagnostics": func() error { return store.VerifyReadOnly("203.0.113.5:22", second) },
	} {
		if err := verify(); !errors.Is(err, ErrRuntimeHostKeyChanged) {
			t.Fatalf("%s: a changed key at a held address must be refused, got %v", name, err)
		}
	}
	if backend.pins["203.0.113.5:22"] != ssh.FingerprintSHA256(first) {
		t.Fatal("a refused key must never replace the pin")
	}
}
