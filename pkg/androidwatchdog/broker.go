// Package androidwatchdog contains the server-side continuity primitives.
package androidwatchdog

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"
)

var ErrLease = errors.New("androidwatchdog: revoked satellite or invalid lease")

const maxRevokedEntries = 4096
const revocationRetention = time.Hour

// RevocationStore is durable enrollment-revocation custody. Unavailable reads
// refuse registration and dispatch. Revocations are never inferred from age.
type RevocationStore interface {
	IsRevoked(ctx context.Context, satelliteID string) (bool, error)
	RecordRevoked(ctx context.Context, satelliteID string, revokedAt time.Time) error
}
type revocation struct {
	at        time.Time
	persisted bool
}

// Broker serializes dispatch and revocation. A caller must use Dispatch for
// every job, so revocation cannot race a previously authorized dispatch.
type Broker struct {
	mu        sync.Mutex
	revoked   map[string]revocation
	streams   map[string]map[*stream]struct{}
	store     RevocationStore
	saturated bool
}
type stream struct {
	closer  io.Closer
	timer   *time.Timer
	expires time.Time
}

func NewBroker(stores ...RevocationStore) *Broker {
	b := &Broker{revoked: make(map[string]revocation), streams: make(map[string]map[*stream]struct{})}
	if len(stores) > 0 {
		b.store = stores[0]
	}
	return b
}
func (b *Broker) denied(id string) bool {
	if id == "" || b.saturated {
		return true
	}
	_, revoked := b.revoked[id]
	return revoked
}

// External storage never runs under the revocation lock. A stalled store must
// not delay closing an existing stream; local custody is checked after the read.
func (b *Broker) storeDenied(ctx context.Context, id string) bool {
	if b.store == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	revoked, err := b.store.IsRevoked(ctx, id)
	return err != nil || revoked || ctx.Err() != nil
}

// Register takes ownership of closer on success. A lease is at most one hour.
func (b *Broker) Register(id string, expires time.Time, closer io.Closer) error {
	_, err := b.RegisterLease(context.Background(), id, expires, closer)
	return err
}

// RegisterLease returns an idempotent release function for disconnected clients.
func (b *Broker) RegisterLease(ctx context.Context, id string, expires time.Time, closer io.Closer) (func(), error) {
	if ctx.Err() != nil || b.storeDenied(ctx, id) {
		return nil, ErrLease
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	if closer == nil || b.denied(id) || !expires.After(now) || expires.After(now.Add(time.Hour)) {
		return nil, ErrLease
	}
	s := &stream{closer: closer, expires: expires}
	if b.streams[id] == nil {
		b.streams[id] = make(map[*stream]struct{})
	}
	b.streams[id][s] = struct{}{}
	s.timer = time.AfterFunc(time.Until(expires), func() { b.expire(id, s) })
	return func() { b.expire(id, s) }, nil
}
func (b *Broker) expire(id string, s *stream) {
	b.mu.Lock()
	if _, ok := b.streams[id][s]; !ok {
		b.mu.Unlock()
		return
	}
	s.timer.Stop()
	delete(b.streams[id], s)
	if len(b.streams[id]) == 0 {
		delete(b.streams, id)
	}
	b.mu.Unlock()
	_ = s.closer.Close()
}

// Dispatch runs a nonblocking enqueue while holding the revocation lock.
// The callback must not re-enter the broker or block on network I/O.
func (b *Broker) Dispatch(id string, enqueue func() error) error {
	return b.DispatchContext(context.Background(), id, enqueue)
}
func (b *Broker) DispatchContext(ctx context.Context, id string, enqueue func() error) error {
	if ctx.Err() != nil || b.storeDenied(ctx, id) {
		return ErrLease
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if enqueue == nil || b.denied(id) {
		return ErrLease
	}
	now := time.Now()
	for s := range b.streams[id] {
		if now.Before(s.expires) {
			return enqueue()
		}
	}
	return ErrLease
}

// Revoke rejects new streams and dispatch, then closes all open streams.
func (b *Broker) Revoke(id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = b.RevokeContext(ctx, id)
}
func (b *Broker) RevokeContext(ctx context.Context, id string) error {
	if id == "" {
		return ErrLease
	}
	now := time.Now()
	b.mu.Lock()
	if _, exists := b.revoked[id]; !exists && len(b.revoked) >= maxRevokedEntries {
		// Only persisted, expired cache records can be forgotten. The durable
		// store remains authoritative. Without one, saturation fails closed.
		oldestID := ""
		oldest := now
		for candidate, entry := range b.revoked {
			if entry.persisted && now.Sub(entry.at) >= revocationRetention && entry.at.Before(oldest) {
				oldestID = candidate
				oldest = entry.at
			}
		}
		if oldestID != "" {
			delete(b.revoked, oldestID)
		} else {
			b.saturated = true
		}
	}
	if len(b.revoked) < maxRevokedEntries {
		b.revoked[id] = revocation{at: now}
	}
	active := b.streams[id]
	delete(b.streams, id)
	for s := range active {
		s.timer.Stop()
	}
	b.mu.Unlock()
	for s := range active {
		_ = s.closer.Close()
	}
	if b.store != nil {
		if err := b.store.RecordRevoked(ctx, id, now); err != nil {
			return err
		}
		b.mu.Lock()
		if entry, ok := b.revoked[id]; ok && entry.at.Equal(now) {
			entry.persisted = true
			b.revoked[id] = entry
		}
		b.mu.Unlock()
	}
	return nil
}

// ContinuityEvent is an outbound authority event. Payloads must already be
// authorized and signed by the producing application before Publish.
type ContinuityEvent struct {
	Type    string `json:"type"`
	Payload any    `json:"payload"`
}
type Subscription struct {
	done      chan struct{}
	events    chan ContinuityEvent
	once      sync.Once
	release   func()
	closeHook func()
}

func (s *Subscription) Close() error {
	s.once.Do(func() {
		close(s.done)
		if s.closeHook != nil {
			s.closeHook()
		}
	})
	return nil
}
func (s *Subscription) Done() <-chan struct{}          { return s.done }
func (s *Subscription) Events() <-chan ContinuityEvent { return s.events }
func (s *Subscription) Release()                       { s.release() }
func (b *Broker) Subscribe(ctx context.Context, id string, expires time.Time, closeHooks ...func()) (*Subscription, error) {
	s := &Subscription{done: make(chan struct{}), events: make(chan ContinuityEvent, 16)}
	if len(closeHooks) > 0 {
		s.closeHook = closeHooks[0]
	}
	release, err := b.RegisterLease(ctx, id, expires, s)
	if err != nil {
		return nil, err
	}
	s.release = release
	return s, nil
}
func (b *Broker) Publish(ctx context.Context, id string, event ContinuityEvent) error {
	return b.DispatchContext(ctx, id, func() error {
		for active := range b.streams[id] {
			if !time.Now().Before(active.expires) {
				continue
			}
			if subscriber, ok := active.closer.(*Subscription); ok {
				select {
				case subscriber.events <- event:
				default:
					return errors.New("androidwatchdog: subscriber queue full")
				}
			}
		}
		return nil
	})
}
