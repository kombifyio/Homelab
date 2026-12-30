package guardbinding

import (
	"testing"
	"time"
)

func TestTenantHandoffConsumptionIsBoundToKeyPairingAndExpiry(t *testing.T) {
	now := time.Date(2026, 10, 26, 9, 0, 0, 0, time.UTC)
	record := HandoffConfirmationRecord{
		TenantID: "tenant-a", ConfirmationSHA256: ConfirmationHash("code"), Disposition: HandoffExport,
		KeyThumbprint: "key-x", ExpiresAt: now.Add(time.Hour),
	}
	first := HandoffPresentation{
		ConfirmationSHA256: ConfirmationHash("code"), Disposition: HandoffExport, ReceiptDigest: "digest",
		ConsumerTenantID: "tenant-b", ConsumerWorkerID: "worker-b", KeyThumbprint: "key-x", Now: now,
	}
	if repeat, ok := DecideHandoffConsumption(record, first); !ok || repeat {
		t.Fatalf("first consumption = repeat %t ok %t", repeat, ok)
	}
	refused := map[string]func(HandoffPresentation) HandoffPresentation{
		"wrong code": func(p HandoffPresentation) HandoffPresentation {
			p.ConfirmationSHA256 = ConfirmationHash("other")
			return p
		},
		"other disposition":           func(p HandoffPresentation) HandoffPresentation { p.Disposition = HandoffQuarantine; return p },
		"another server key":          func(p HandoffPresentation) HandoffPresentation { p.KeyThumbprint = "key-y"; return p },
		"no key proof":                func(p HandoffPresentation) HandoffPresentation { p.KeyThumbprint = ""; return p },
		"expired":                     func(p HandoffPresentation) HandoffPresentation { p.Now = record.ExpiresAt; return p },
		"rebind into the same tenant": func(p HandoffPresentation) HandoffPresentation { p.ConsumerTenantID = "tenant-a"; return p },
	}
	for name, change := range refused {
		if _, ok := DecideHandoffConsumption(record, change(first)); ok {
			t.Fatalf("%s was accepted", name)
		}
	}
	unbound := record
	unbound.KeyThumbprint = ""
	if _, ok := DecideHandoffConsumption(unbound, first); ok {
		t.Fatal("a confirmation bound to no key was accepted as a wildcard")
	}
	consumedAt := now
	record.ReceiptDigest, record.ReceiptedAt = "digest", &consumedAt
	record.ConsumerTenantID, record.ConsumerWorkerID, record.ConsumerKey = "tenant-b", "worker-b", "key-x"
	retry := first
	retry.Now = now.Add(HandoffRepeatWindow - time.Second)
	if repeat, ok := DecideHandoffConsumption(record, retry); !ok || !repeat {
		t.Fatalf("same pairing retry = repeat %t ok %t", repeat, ok)
	}
	replays := map[string]func(HandoffPresentation) HandoffPresentation{
		"replay by another pairing":  func(p HandoffPresentation) HandoffPresentation { p.ConsumerWorkerID = "worker-c"; return p },
		"replay into another tenant": func(p HandoffPresentation) HandoffPresentation { p.ConsumerTenantID = "tenant-c"; return p },
		"another receipt":            func(p HandoffPresentation) HandoffPresentation { p.ReceiptDigest = "other"; return p },
		"after the repeat window":    func(p HandoffPresentation) HandoffPresentation { p.Now = now.Add(HandoffRepeatWindow); return p },
	}
	for name, change := range replays {
		if _, ok := DecideHandoffConsumption(record, change(retry)); ok {
			t.Fatalf("%s was accepted", name)
		}
	}
	record.ExpiresAt = now.Add(time.Minute)
	if _, ok := DecideHandoffConsumption(record, retry); ok {
		t.Fatal("a repeat after expiry was accepted")
	}
}
