package servermaintenance

import (
	"encoding/json"
	"os"
	"time"

	"github.com/kombifyio/homelab/pkg/guardrelease"
)

// ReleaseWindowMinimum validates control-plane configuration using full native
// StackKits publication history and returns its supported-window boundary.
// Older in-window releases retain observation even when they lack the safe
// host-update capability; that capability is not the support-window floor.
func ReleaseWindowMinimum(path string, now time.Time) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	var history []guardrelease.PublishedRelease
	if err := json.Unmarshal(raw, &history); err != nil {
		return "", err
	}
	boundary, err := guardrelease.SupportedWindowBoundary(history, "v", now)
	if err != nil {
		return "", err
	}
	return "v" + boundary, nil
}
