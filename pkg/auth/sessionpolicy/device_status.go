package sessionpolicy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/servicecall"
)

const deviceStatusInterval = 60 * time.Second

type deviceStatusEntry struct {
	mu      sync.Mutex
	checked time.Time
	revoked bool
}

type DeviceStatus struct {
	call    deviceForwarder
	origin  string
	mu      sync.Mutex
	entries map[string]*deviceStatusEntry
}

type deviceForwarder interface {
	Do(context.Context, *http.Request, *servicecall.OnBehalfOf) (*http.Response, error)
}

func NewDeviceStatus(call deviceForwarder, origin string) *DeviceStatus {
	return &DeviceStatus{call: call, origin: origin, entries: make(map[string]*deviceStatusEntry)}
}

func (s *DeviceStatus) Removed(ctx context.Context, deviceID, subject string) bool {
	if s == nil || deviceID == "" {
		return false
	}
	key := subject + "\n" + deviceID
	s.mu.Lock()
	entry := s.entries[key]
	if entry == nil {
		entry = &deviceStatusEntry{}
		s.entries[key] = entry
	}
	s.mu.Unlock()
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.revoked || time.Since(entry.checked) < deviceStatusInterval {
		return entry.revoked
	}
	// An error is also cached: an outage never creates a per-request retry storm.
	entry.checked = time.Now()
	revoked, err := s.lookup(ctx, deviceID, subject)
	if err == nil {
		entry.revoked = revoked
	} else {
		slog.Warn("device status unavailable; admitting established session", "error", err)
	}
	return entry.revoked
}

func (s *DeviceStatus) lookup(ctx context.Context, deviceID, subject string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	raw, _ := json.Marshal(map[string]string{"client": "homelab-desktop", "subject": subject})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.origin+"/v1/devices/"+url.PathEscape(deviceID)+"/status", bytes.NewReader(raw))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.call.Do(ctx, req, nil)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("device status: HTTP %d", resp.StatusCode)
	}
	var answer struct {
		DeviceID string `json:"device_id"`
		Subject  string `json:"subject"`
		Status   string `json:"status"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8192)).Decode(&answer); err != nil {
		return false, err
	}
	if answer.DeviceID != deviceID || answer.Subject != subject || (answer.Status != "active" && answer.Status != "revoked") {
		return false, fmt.Errorf("invalid device status answer")
	}
	return answer.Status == "revoked", nil
}
