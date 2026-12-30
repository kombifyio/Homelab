package workerauth

import (
	"errors"
	"testing"
	"time"
)

func TestVerifyRejectsSignedTokenAtExpiration(t *testing.T) {
	now := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	token, err := Issue([]byte("secret"), Claims{
		TenantID: "tenant-1", ServerID: "server-1", RuntimeAgentID: "agent-1",
	}, now, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Verify([]byte("secret"), token, now.Add(time.Second)); !errors.Is(err, ErrExpiredToken) {
		t.Fatalf("Verify at exp = %v, want ErrExpiredToken", err)
	}
	if _, err := Verify([]byte("rotated-secret"), token, now); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("Verify with rotated key = %v, want ErrInvalidToken", err)
	}
}
