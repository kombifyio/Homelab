package androidwatchdog

import (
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
