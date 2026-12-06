// Package hmacpool reuses keyed HMAC-SHA256 states so hot verification paths
// avoid rebuilding the keyed inner/outer hash and copying each message per call.
//
// Every result equals crypto/hmac.New(sha256.New, key) over the same message:
// a state is reset to its keyed initial state before it is reused, and each
// state belongs to one goroutine between Get and Put. Callers still compare
// MACs with hmac.Equal.
//
// The process-wide registry is bounded: at most maxKeys keys of at most
// maxKeyBytes each, and pooled message buffers above maxRetainedBuf are
// dropped. Pooled states are released by the garbage collector like any
// sync.Pool content.
package hmacpool

import (
	"crypto/hmac"
	"crypto/sha256"
	"hash"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	maxKeys        = 32
	maxKeyBytes    = 4096
	maxRetainedBuf = 16 << 10
)

// Key holds reusable HMAC-SHA256 states for one key.
type Key struct {
	pool sync.Pool
}

type state struct {
	mac    hash.Hash
	buf    []byte
	digest [sha256.Size]byte
}

// New returns a Key for key. key is copied.
func New(key []byte) *Key {
	keyCopy := append([]byte(nil), key...)
	k := &Key{}
	k.pool.New = func() any {
		return &state{mac: hmac.New(sha256.New, keyCopy), buf: make([]byte, 0, 512)}
	}
	return k
}

var (
	registry   atomic.Pointer[map[string]*Key]
	registryMu sync.Mutex
)

// For returns the shared Key for secret. Keys longer than maxKeyBytes are not
// retained; once maxKeys distinct keys are registered the registry restarts
// empty, so its size never exceeds maxKeys.
func For(secret string) *Key {
	if m := registry.Load(); m != nil {
		if k, ok := (*m)[secret]; ok {
			return k
		}
	}
	if len(secret) > maxKeyBytes {
		return New([]byte(secret))
	}
	registryMu.Lock()
	defer registryMu.Unlock()
	cur := registry.Load()
	if cur != nil {
		if k, ok := (*cur)[secret]; ok {
			return k
		}
	}
	next := make(map[string]*Key, 4)
	if cur != nil && len(*cur) < maxKeys {
		for s, k := range *cur {
			next[s] = k
		}
	}
	k := New([]byte(secret))
	next[strings.Clone(secret)] = k
	registry.Store(&next)
	return k
}

// Sum returns HMAC-SHA256(key, msg).
func (k *Key) Sum(msg string) [sha256.Size]byte {
	s := k.pool.Get().(*state)
	s.buf = append(s.buf[:0], msg...)
	_, _ = s.mac.Write(s.buf)
	clear(s.buf)
	if cap(s.buf) > maxRetainedBuf {
		s.buf = nil
	}
	return k.finish(s)
}

// SumBytes returns HMAC-SHA256(key, msg).
func (k *Key) SumBytes(msg []byte) [sha256.Size]byte {
	s := k.pool.Get().(*state)
	_, _ = s.mac.Write(msg)
	return k.finish(s)
}

func (k *Key) finish(s *state) (out [sha256.Size]byte) {
	sum := s.mac.Sum(s.digest[:0])
	copy(out[:], sum)
	clear(s.digest[:])
	s.mac.Reset()
	k.pool.Put(s)
	return out
}
