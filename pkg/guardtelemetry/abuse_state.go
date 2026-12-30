package guardtelemetry

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/privatefs"
)

type persistedAbuseState struct {
	Epoch               string   `json:"epoch"`
	Sequence            int64    `json:"sequence"`
	CurrentDay          string   `json:"current_day,omitempty"`
	DaySustainedSeconds int64    `json:"day_sustained_seconds,omitempty"`
	QualifiedDays       []string `json:"qualified_days,omitempty"`
	CryptoMiningActive  bool     `json:"crypto_mining_active,omitempty"`
	PortScanActive      bool     `json:"port_scan_active,omitempty"`
}

// SetLogger attaches a structured logger for persistence warnings.
func (d *AbuseDetector) SetLogger(log *slog.Logger) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.log = log
	d.mu.Unlock()
}

func (d *AbuseDetector) warnPersistLocked(err error) {
	if err == nil {
		return
	}
	logger := d.log
	if logger == nil {
		logger = slog.Default()
	}
	logger.Warn("guard_abuse_state_persist_failed", "error", err.Error())
}

// Close releases the optional private custody root.
func (d *AbuseDetector) Close() error {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.root == nil {
		return nil
	}
	err := d.root.Close()
	d.root = nil
	return err
}

func (d *AbuseDetector) loadState() error {
	if d.root == nil {
		return nil
	}
	f, err := privatefs.OpenFile(d.root, abuseStateFile, os.O_RDONLY, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return d.persistStateLocked(time.Now().UTC(), true)
		}
		return err
	}
	raw, readErr := io.ReadAll(io.LimitReader(f, maxAbuseStateFileBytes+1))
	_ = f.Close()
	if readErr != nil {
		return readErr
	}
	if len(raw) > maxAbuseStateFileBytes {
		return d.persistStateLocked(time.Now().UTC(), true)
	}
	var st persistedAbuseState
	if json.Unmarshal(raw, &st) != nil {
		return d.persistStateLocked(time.Now().UTC(), true)
	}
	// Never restore a persisted epoch or sequence: every Guard process start
	// mints a fresh monotonic timestamp-based epoch with sequence starting at 1
	// and emits one initial baseline report so stale server findings clear.
	d.currentDay = strings.TrimSpace(st.CurrentDay)
	if st.DaySustainedSeconds > 0 {
		d.daySustainedDur = time.Duration(st.DaySustainedSeconds) * time.Second
	}
	for _, day := range st.QualifiedDays {
		if _, parseErr := time.Parse("2006-01-02", day); parseErr == nil {
			d.qualifiedDays[day] = true
		}
	}
	d.cryptoActive = st.CryptoMiningActive
	d.portScanActive = st.PortScanActive
	d.reportedCryptoActive = st.CryptoMiningActive
	d.reportedPortActive = st.PortScanActive
	return nil
}

func (d *AbuseDetector) persistStateLocked(now time.Time, force bool) error {
	if d.root == nil {
		return nil
	}
	if !force && !d.lastPersistedAt.IsZero() && now.Sub(d.lastPersistedAt) < abuseStatePersistInterval {
		return nil
	}
	days := make([]string, 0, len(d.qualifiedDays))
	for day := range d.qualifiedDays {
		days = append(days, day)
	}
	sort.Strings(days)
	raw, err := json.Marshal(persistedAbuseState{
		Epoch:               d.epoch,
		Sequence:            d.sequence,
		CurrentDay:          d.currentDay,
		DaySustainedSeconds: int64(d.daySustainedDur / time.Second),
		QualifiedDays:       days,
		CryptoMiningActive:  d.cryptoActive,
		PortScanActive:      d.portScanActive,
	})
	if err != nil {
		return err
	}
	if err := privatefs.Replace(d.root, abuseStateFile, raw, 0o600); err != nil {
		return err
	}
	d.lastPersistedAt = now
	return nil
}
