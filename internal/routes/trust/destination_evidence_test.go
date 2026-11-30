package trust

import (
	"context"
	"testing"

	"github.com/kombifyio/homelab/internal/preenrollment"
)

// The Gateway's untrusted-read check lets an agent reach a server over SSH
// without a click only when the person set that destination themselves
// (platform-pjs4av, kombify-Gateway ADR 0045 section 3a).
func TestPreEnrollmentSetByPersonCountsOnlyTheTargetThePersonEntered(t *testing.T) {
	entered := func(ctx context.Context, host string, port int) map[string]any {
		config := map[string]any{"server_remote_host": host, "server_remote_user": "admin"}
		if port != 0 {
			config["server_remote_port"] = port
		}
		preenrollment.Record(ctx, config, preenrollment.StoredTarget(config), true)
		return config
	}
	person := context.Background()
	agent := preenrollment.MarkAgentCall(context.Background())

	configs := []map[string]any{
		// The person entered this server in their own wizard request.
		entered(person, "Server.Example.org", 0),
		entered(person, "2001:db8::7", 2222),
		// An agent's request stored this target: no evidence.
		entered(agent, "agent.example.net", 22),
		// A stack written before the record existed carries no marker: no evidence.
		{"server_remote_host": "legacy.example.org", "server_remote_user": "admin"},
	}
	// An agent's later write that keeps the person's target keeps the record;
	// one that moves the target drops it.
	moved := entered(person, "moved.example.org", 22)
	moved["server_remote_host"] = "elsewhere.example.org"
	preenrollment.Record(agent, moved, preenrollment.StoredTarget(moved), true)
	configs = append(configs, moved)

	answer := preenrollment.SetByPerson(configs, []string{
		"server.example.org:22", "server.example.org", "[2001:db8::7]:2222",
		"server.example.org:2200", "[2001:db8::7]:22",
		"agent.example.net:22", "legacy.example.org:22",
		"moved.example.org:22", "elsewhere.example.org:22", "not a host",
	})
	want := map[string]bool{
		"server.example.org:22": true, "server.example.org": true, "[2001:db8::7]:2222": true,
		"server.example.org:2200": false, "[2001:db8::7]:22": false,
		"agent.example.net:22": false, "legacy.example.org:22": false,
		"moved.example.org:22": false, "elsewhere.example.org:22": false, "not a host": false,
	}
	for host, expected := range want {
		if got, ok := answer[host]; !ok || got != expected {
			t.Errorf("preenrollment.SetByPerson(%q) = %v, %v; want %v", host, got, ok, expected)
		}
	}
	if len(answer) != len(want) {
		t.Fatalf("answer has %d entries, want %d", len(answer), len(want))
	}
}
