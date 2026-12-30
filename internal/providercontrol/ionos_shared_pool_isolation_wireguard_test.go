package providercontrol

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kombifyio/homelab/internal/ionospooltunnel"
)

func testConfig() string {
	private := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("a", 32)))
	public := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("b", 32)))
	return "[Interface]\nPrivateKey = " + private + "\nAddress = 100.64.200.2/32\n[Peer]\nPublicKey = " + public + "\nEndpoint = 192.0.2.10:51820\nAllowedIPs = 100.64.200.10/32\nPersistentKeepalive = 25\n"
}

func TestWorkerConfigCannotInstallHooksOrBroadPeers(t *testing.T) {
	worker := strings.ReplaceAll(testConfig(), "100.64.200.2/32", "100.64.200.20/32")
	worker = strings.ReplaceAll(worker, "100.64.200.10/32", "100.64.200.2/32")
	worker = strings.ReplaceAll(worker, "Endpoint = 192.0.2.10:51820\n", "")
	worker = strings.ReplaceAll(worker, "PersistentKeepalive = 25\n", "")
	worker = strings.ReplaceAll(worker, "[Peer]", "ListenPort = 51820\n[Peer]")
	path := filepath.Join(t.TempDir(), "worker.conf")
	if err := os.WriteFile(path, []byte(worker), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ionospooltunnel.WorkerConfig(path); err != nil {
		t.Fatal("valid worker configuration refused")
	}
	for _, input := range []string{worker + "PostUp = ignored\n", strings.ReplaceAll(worker, "100.64.200.2/32", "100.64.200.0/24"), strings.ReplaceAll(worker, "ListenPort = 51820", "ListenPort = 53")} {
		if err := os.WriteFile(path, []byte(input), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := ionospooltunnel.WorkerConfig(path); err == nil {
			t.Fatal("unsafe worker enrollment accepted")
		}
	}
}
