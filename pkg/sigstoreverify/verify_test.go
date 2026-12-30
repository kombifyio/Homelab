package sigstoreverify

import (
	"testing"
)

func TestRejectsForgedBundle(t *testing.T) {
	verifier, err := New(Options{Identity: Identity{Issuer: "https://token.actions.githubusercontent.com", SANRegexp: "^https://github.com/example/workflow$"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := verifier.Verify([]byte("feed"), []byte(`{}`)); err == nil {
		t.Fatal("forged bundle accepted")
	}
}
