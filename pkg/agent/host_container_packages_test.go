package agent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const custodyFixture = `{"apiVersion":"stackkit.own-application-custody/v1","applications":{
 "blog":{"state":"running","bundle":{"application":{"name":"blog","adoptedFrom":{"containerId":"a"},"integrationOptions":{"securityObservability":true}},"installation":{"nodeRef":"node1"}}},
 "notes":{"state":"running","bundle":{"application":{"name":"notes","adoptedFrom":{"containerId":"b"},"integrationOptions":{"securityObservability":false}},"installation":{"nodeRef":"node1"}}},
 "gone":{"state":"removed","bundle":{"application":{"name":"gone","adoptedFrom":{"containerId":"c"},"integrationOptions":{"securityObservability":true}},"installation":{"nodeRef":"node1"}}},
 "own":{"state":"running","bundle":{"application":{"name":"own","integrationOptions":{"securityObservability":true}},"installation":{"nodeRef":"node1"}}},
 "mismatch":{"state":"running","bundle":{"application":{"name":"other","adoptedFrom":{"containerId":"d"},"integrationOptions":{"securityObservability":true}},"installation":{"nodeRef":"node1"}}}
}}`

func custodyWorkspace(t *testing.T, content string) string {
	t.Helper()
	workspace := t.TempDir()
	dir := filepath.Join(workspace, ".stackkit", "own-applications")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return workspace
}

func refusalCode(err error) string {
	var refusal *hostOperationRefusal
	if errors.As(err, &refusal) {
		return refusal.code
	}
	if err != nil {
		return "error"
	}
	return ""
}

func TestAdmitStackedOwnApplicationRefusesUnsafeCustody(t *testing.T) {
	malformed := custodyWorkspace(t, "{")
	if got := refusalCode(admitStackedOwnApplication(malformed, "stackkit-own-blog-node1")); got != hostCodeContainerNotStacked {
		t.Errorf("malformed custody admitted: %q", got)
	}
	target := custodyWorkspace(t, custodyFixture)
	linked := t.TempDir()
	if err := os.MkdirAll(filepath.Join(linked, ".stackkit", "own-applications"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(target, ownApplicationCustodyPath), filepath.Join(linked, ownApplicationCustodyPath)); err != nil {
		t.Fatal(err)
	}
	if got := refusalCode(admitStackedOwnApplication(linked, "stackkit-own-blog-node1")); got != hostCodeContainerNotStacked {
		t.Errorf("symlinked custody admitted: %q", got)
	}
	large := custodyWorkspace(t, `{"applications":{},"pad":"`+strings.Repeat("x", ownApplicationCustodyLimit)+`"}`)
	if got := refusalCode(admitStackedOwnApplication(large, "stackkit-own-blog-node1")); got != hostCodeContainerNotStacked {
		t.Errorf("oversized custody admitted: %q", got)
	}
}
