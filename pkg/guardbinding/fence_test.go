package guardbinding

import (
	"testing"
	"time"
)

// The authority of a received command ends at the earlier of its absolute
// expiry and the lifetime it had left at receipt on the monotonic clock, so a
// wall clock set back cannot extend it.
func TestAuthorityEndsAtTheEarlierOfAbsoluteAndMonotonicExpiry(t *testing.T) {
	received := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	window := AuthorityWindow{ExpiresAt: received.Add(2 * time.Minute), ReceivedAt: received, ReceivedMono: time.Hour}

	if denial := window.Check(received.Add(time.Minute), time.Hour+time.Minute); denial != nil {
		t.Fatalf("authority within both bounds was denied: %v", denial)
	}
	// One minute of wall time but more than two of monotonic time: the clock
	// was set back within the tolerated margin, the lifetime is still spent.
	denial := window.Check(received.Add(time.Minute), time.Hour+2*time.Minute+time.Second)
	if denial == nil || denial.Code != CodeAuthorityExpired {
		t.Fatalf("spent monotonic lifetime admitted an effect: %v", denial)
	}
}
