package agentcontrol

import (
	"encoding/base64"
	"testing"
)

func TestRILQueueCustodyFailsClosed(t *testing.T) {
	t.Setenv(rilQueueKeyEnv, "")
	if ValidateRILQueueCustody() == nil {
		t.Fatal("missing encryption custody accepted")
	}
	t.Setenv(rilQueueKeyEnv, "not-a-key")
	if ValidateRILQueueCustody() == nil {
		t.Fatal("malformed encryption custody accepted")
	}
	t.Setenv(rilQueueKeyEnv, base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if err := ValidateRILQueueCustody(); err != nil {
		t.Fatalf("valid synthetic custody refused: %v", err)
	}
}
