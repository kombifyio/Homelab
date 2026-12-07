package jobs

import (
	"encoding/json"
	"strings"
	"testing"
)

const keyPathCanary = "/etc/kombify-3a34g13-canary"

func TestPlatformNodeSSHBootstrapIgnoresKeyPath(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		primary, secondary, values map[string]interface{}
	}{
		{"primary key_path", map[string]interface{}{"host": "10.0.0.5", "key_path": keyPathCanary}, nil, nil},
		{"primary keyPath", map[string]interface{}{"host": "10.0.0.5", "keyPath": keyPathCanary}, nil, nil},
		{"secondary key_path", map[string]interface{}{"host": "10.0.0.5"}, map[string]interface{}{"key_path": keyPathCanary}, nil},
		{"secondary keyPath", map[string]interface{}{"host": "10.0.0.5"}, map[string]interface{}{"keyPath": keyPathCanary}, nil},
		{"metadata ssh_key_path", map[string]interface{}{"host": "10.0.0.5"}, nil, map[string]interface{}{"ssh_key_path": keyPathCanary}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ssh := sshBootstrapFromMaps(tc.primary, tc.secondary, tc.values, PlatformNode{})
			if ssh == nil || ssh.Host != "10.0.0.5" {
				t.Fatalf("bootstrap lost: %+v", ssh)
			}
			b, err := json.Marshal(ssh)
			if err != nil {
				t.Fatalf("marshal bootstrap: %v", err)
			}
			if strings.Contains(string(b), keyPathCanary) {
				t.Fatalf("key path ingested: %s", b)
			}
		})
	}
	// A key path alone is no SSH bootstrap.
	if ssh := sshBootstrapFromMaps(map[string]interface{}{"key_path": keyPathCanary}, nil, nil, PlatformNode{}); ssh != nil {
		t.Fatalf("key path alone produced bootstrap %+v", ssh)
	}
	// Inline key material is still taken over.
	ssh := sshBootstrapFromMaps(map[string]interface{}{"host": "10.0.0.5", "private_key": "INLINE"}, nil, nil, PlatformNode{})
	if ssh == nil || ssh.PrivateKey != "INLINE" {
		t.Fatalf("inline key lost: %+v", ssh)
	}
}

func TestUIConverterIgnoresSSHKeyPath(t *testing.T) {
	for _, top := range []map[string]interface{}{
		{"user": "admin", "port": 2222, "key_path": keyPathCanary},
		{"user": "admin", "port": 2222, "keyPath": keyPathCanary},
	} {
		ssh := stackKitSSHToKombinationSSH(top, map[string]interface{}{"host": "10.0.0.6", "ssh": map[string]interface{}{"key_path": keyPathCanary}})
		if ssh == nil || ssh.Host != "10.0.0.6" || ssh.User != "admin" || ssh.Port != 2222 {
			t.Fatalf("ssh config lost: %+v", ssh)
		}
		b, err := json.Marshal(ssh)
		if err != nil {
			t.Fatalf("marshal ssh config: %v", err)
		}
		if strings.Contains(string(b), keyPathCanary) {
			t.Fatalf("key path ingested: %s", b)
		}
	}
}
