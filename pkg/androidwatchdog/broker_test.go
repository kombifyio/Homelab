package androidwatchdog

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type testCloser struct {
	closed chan struct{}
	count  atomic.Int32
}

func (c *testCloser) Close() error {
	if c.count.Add(1) == 1 {
		close(c.closed)
	}
	return nil
}

func TestRevocationClosesStreamsAndStopsDispatch(t *testing.T) {
	b := NewBroker()
	c := &testCloser{closed: make(chan struct{})}
	if err := b.Register("sat", time.Now().Add(time.Minute), c); err != nil {
		t.Fatal(err)
	}
	b.Revoke("sat")
	select {
	case <-c.closed:
	default:
		t.Fatal("stream remained open")
	}
	if err := b.Dispatch("sat", func() error { t.Fatal("dispatched after revocation"); return nil }); err == nil {
		t.Fatal("dispatch accepted")
	}
	if err := b.Register("sat", time.Now().Add(time.Minute), c); err == nil {
		t.Fatal("revoked satellite registered")
	}
}
func TestLeaseExpiryClosesStreamAndStopsDispatch(t *testing.T) {
	b := NewBroker()
	c := &testCloser{closed: make(chan struct{})}
	if err := b.Register("sat", time.Now().Add(20*time.Millisecond), c); err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.closed:
	case <-time.After(time.Second):
		t.Fatal("stream remained open")
	}
	if err := b.Dispatch("sat", func() error { return nil }); err == nil {
		t.Fatal("expired stream dispatched")
	}
}

type memoryRevocationStore struct {
	mu      sync.Mutex
	revoked map[string]bool
	fail    bool
}

func (s *memoryRevocationStore) IsRevoked(_ context.Context, id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail {
		return false, errors.New("offline")
	}
	return s.revoked[id], nil
}
func (s *memoryRevocationStore) RecordRevoked(_ context.Context, id string, _ time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail {
		return errors.New("offline")
	}
	s.revoked[id] = true
	return nil
}
func TestBrokerDurableRevocationsAndBoundedCache(t *testing.T) {
	store := &memoryRevocationStore{revoked: map[string]bool{}}
	b := NewBroker(store)
	for i := 0; i < maxRevokedEntries; i++ {
		id := fmt.Sprint(i)
		b.revoked[id] = revocation{time.Now().Add(-2 * time.Hour), true}
		store.revoked[id] = true
	}
	if err := b.RevokeContext(context.Background(), "new"); err != nil {
		t.Fatal(err)
	}
	if len(b.revoked) != maxRevokedEntries {
		t.Fatalf("unbounded cache: %d", len(b.revoked))
	}
	c := &testCloser{closed: make(chan struct{})}
	if err := b.Register("0", time.Now().Add(time.Minute), c); err == nil {
		t.Fatal("persisted revocation forgotten")
	}
	// A new broker after a restart still consults durable enrollment custody.
	if err := NewBroker(store).Register("new", time.Now().Add(time.Minute), c); err == nil {
		t.Fatal("revocation lost on restart")
	}
	store.fail = true
	if err := b.Register("unseen", time.Now().Add(time.Minute), c); err == nil {
		t.Fatal("store outage admitted")
	}
	if err := b.RevokeContext(context.Background(), "unpersisted"); err == nil {
		t.Fatal("write outage hidden")
	}
	if err := b.Register("unpersisted", time.Now().Add(time.Minute), c); err == nil {
		t.Fatal("failed persistence forgot revocation")
	}
}
func TestBrokerWithoutDurableStoreSaturatesClosed(t *testing.T) {
	b := NewBroker()
	for i := 0; i < maxRevokedEntries+10; i++ {
		b.Revoke(fmt.Sprint(i))
	}
	if len(b.revoked) > maxRevokedEntries {
		t.Fatal("unbounded cache")
	}
	if err := b.Register("unknown", time.Now().Add(time.Minute), &testCloser{closed: make(chan struct{})}); err == nil {
		t.Fatal("saturated cache admitted unknown enrollment")
	}
}
func TestBrokerOutboundSubscriptionReleaseAndRevocation(t *testing.T) {
	b := NewBroker()
	sub, err := b.Subscribe(context.Background(), "sat", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Publish(context.Background(), "sat", ContinuityEvent{Type: "wake", Payload: "signed-jws"}); err != nil {
		t.Fatal(err)
	}
	select {
	case event := <-sub.Events():
		if event.Type != "wake" {
			t.Fatal(event)
		}
	default:
		t.Fatal("missing outbound event")
	}
	b.Revoke("sat")
	select {
	case <-sub.Done():
	default:
		t.Fatal("revocation did not close SSE")
	}
	sub.Release()
	sub.Release()
	if len(b.streams) != 0 {
		t.Fatal("stream retained")
	}
}

type slowRevocationStore struct {
	started chan struct{}
	unblock chan struct{}
	once    sync.Once
}

func (s *slowRevocationStore) IsRevoked(ctx context.Context, id string) (bool, error) {
	if id != "pending" {
		return false, nil
	}
	s.once.Do(func() { close(s.started) })
	select {
	case <-s.unblock:
		return false, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}
func (s *slowRevocationStore) RecordRevoked(context.Context, string, time.Time) error { return nil }
func TestSlowRevocationReadDoesNotBlockStreamClosure(t *testing.T) {
	store := &slowRevocationStore{started: make(chan struct{}), unblock: make(chan struct{})}
	b := NewBroker(store)
	sub, err := b.Subscribe(context.Background(), "sat", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Release()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		pending, err := b.Subscribe(context.Background(), "pending", time.Now().Add(time.Minute))
		if err == nil {
			pending.Release()
		}
	}()
	<-store.started
	revoked := make(chan struct{})
	go func() { b.Revoke("sat"); close(revoked) }()
	select {
	case <-sub.Done():
	case <-time.After(time.Second):
		close(store.unblock)
		t.Fatal("store read blocked revocation")
	}
	close(store.unblock)
	<-finished
	<-revoked
}
