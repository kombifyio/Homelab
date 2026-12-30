package homeassistant

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Core writes the values it puts back after a start only every 15 minutes and
// when it stops; a native backup does not trigger that. So a copy can hold
// older values than the source showed. This file compares both without
// changing the source.

// shownState is one entity as Core shows it. It stays in memory.
type shownState struct {
	ID         string                     `json:"entity_id"`
	State      string                     `json:"state"`
	Attributes map[string]json.RawMessage `json:"attributes"`
}

func (s shownState) domain() string { return strings.SplitN(s.ID, ".", 2)[0] }

func (s shownState) attribute(name string) string {
	var out string
	_ = json.Unmarshal(s.Attributes[name], &out)
	return out
}

func (s shownState) counts() bool {
	class := s.attribute("state_class")
	return s.domain() == "sensor" && (class == "total" || class == "total_increasing")
}

// keptDomains are the values and switches that exist only inside Core. Timers
// are left out: a running one is as fleeting as a reading.
var keptDomains = domainSet("automation counter input_boolean input_button input_datetime input_number input_select input_text")

// kept says whether nothing but Core's own storage can bring this value back.
// A reading or a counter of a device comes from that device again.
func (s shownState) kept(platform string) bool {
	if keptDomains[s.domain()] {
		return true
	}
	if !s.counts() {
		return false
	}
	switch platform {
	case "utility_meter", "integration":
		return true
	case "":
		// Without a unique ID Core names no platform; its own counters still
		// show what they add up.
		return s.Attributes["last_period"] != nil || s.Attributes["source"] != nil
	}
	return false
}

// readable says whether the state is the value itself.
func (s shownState) readable() bool {
	return s.State != "unavailable" && (s.State != "unknown" || !s.counts())
}

// value writes the same number the same way: Core may show 7 as 7.0.
func (s shownState) value() string {
	switch s.domain() {
	case "input_number", "counter", "sensor":
		if number, err := strconv.ParseFloat(s.State, 64); err == nil {
			return strconv.FormatFloat(number, 'g', -1, 64)
		}
	}
	return s.State
}

func (c *Client) states(ctx context.Context) ([]shownState, error) {
	var out []shownState
	err := c.json(ctx, http.MethodGet, "/api/states", nil, &out)
	return out, err
}

// sourceState is what the source showed right before a backup was ordered.
type sourceState struct {
	takenAt    time.Time
	identities nativeIdentities
	// platforms names what provides each registered entity.
	platforms map[string]string
	states    []shownState
	unread    []string
}

// stateBefore reads the source for a backup that has not begun, nil otherwise:
// a later call would see a source that moved on.
func (c *Client) stateBefore(ctx context.Context, custody OperationCustody, key string) (*sourceState, error) {
	_, begun, err := custody.Lookup(ctx, key)
	if err != nil || begun {
		return nil, err
	}
	return c.sourceState(ctx), nil
}

// sourceState never fails: a copy without this reading is still worth having,
// it only proves nothing about values.
func (c *Client) sourceState(ctx context.Context) *sourceState {
	out := &sourceState{takenAt: time.Now().UTC(), identities: nativeIdentities{}, platforms: map[string]string{}}
	for _, kind := range identityKinds {
		items, err := c.entries(ctx, kind)
		if err == nil {
			out.identities[kind], err = identitiesFrom(kind, items)
		}
		if err != nil {
			delete(out.identities, kind)
			out.unread = append(out.unread, kind)
			continue
		}
		for _, item := range items {
			if kind == "entities" {
				out.platforms[item.EntityID] = item.Platform
			}
		}
	}
	states, err := c.states(ctx)
	if err != nil {
		out.unread = append(out.unread, "states")
	}
	out.states = states
	return out
}

// sourceRecord keeps a sourceState in the backup's receipt. It holds only
// digests keyed with the copy's own recovery key, never a value.
type sourceRecord struct {
	TakenAt time.Time `json:"taken_at"`
	// Identities are digests per kind, Values per entity.
	Identities map[string][]string `json:"identities"`
	Values     map[string]string   `json:"values"`
	// Unclear are kept values the source itself did not show.
	Unclear []string `json:"unclear"`
	Others  int      `json:"others"`
	Unread  []string `json:"unread"`
}

const sourceRecordField = "source_record"

type sealer string

func (key sealer) digest(parts ...string) string {
	mac := hmac.New(sha256.New, []byte(key))
	raw, _ := json.Marshal(append([]string{"kombify-home-assistant-state"}, parts...))
	mac.Write(raw)
	return hex.EncodeToString(mac.Sum(nil)[:16])
}

func (key sealer) identities(kind string, items map[string]string) []string {
	out := make([]string, 0, len(items))
	for id, value := range items {
		out = append(out, key.digest(kind, id, value))
	}
	slices.Sort(out)
	return out
}

func (s *sourceState) seal(key sealer) *sourceRecord {
	out := &sourceRecord{TakenAt: s.takenAt, Identities: map[string][]string{}, Values: map[string]string{}, Unclear: []string{}, Unread: append([]string{}, s.unread...)}
	for kind, items := range s.identities {
		out.Identities[kind] = key.identities(kind, items)
	}
	for _, state := range s.states {
		switch {
		case !state.kept(s.platforms[state.ID]):
			out.Others++
		case !state.readable():
			out.Unclear = append(out.Unclear, state.ID)
		default:
			out.Values[state.ID] = key.digest("value", state.ID, state.value())
		}
	}
	return out
}

// recordIn reads the record of a retained receipt; nil when it has none.
func recordIn(receipt map[string]any) *sourceRecord {
	if receipt[sourceRecordField] == nil {
		return nil
	}
	raw, err := json.Marshal(receipt[sourceRecordField])
	if err != nil {
		return nil
	}
	var out sourceRecord
	if json.Unmarshal(raw, &out) != nil || out.TakenAt.IsZero() {
		return nil
	}
	return &out
}

// answered is a receipt as it may leave this package.
func answered(receipt map[string]any) map[string]any {
	out := maps.Clone(receipt)
	delete(out, sourceRecordField)
	delete(out, copyInstallationField)
	delete(out, copyGenerationField)
	return out
}

// StateEvidence compares a copy, or what was restored from it, with the state
// the source showed right before the backup. It names entities, never values.
type StateEvidence struct {
	TakenAt *time.Time `json:"taken_at,omitempty"`
	// SavedAt is when Core last wrote the values that are in the copy.
	SavedAt *time.Time `json:"saved_at,omitempty"`
	// Matching counts helpers, counters of Core and automation switches with the
	// source's value. Different ones hold another, Uncertain ones cannot be judged.
	Matching  int      `json:"matching"`
	Different []string `json:"different"`
	Uncertain []string `json:"uncertain"`
	// IdentitiesDiffer counts accounts, areas and other entries per kind.
	IdentitiesDiffer map[string]int `json:"identities_differ"`
	// NotCompared counts per domain what Core also saves but a device or service
	// has to confirm. Volatile counts states Core does not save at all.
	NotCompared map[string]int `json:"not_compared,omitempty"`
	Volatile    int            `json:"volatile,omitempty"`
	Unread      []string       `json:"unread"`
	Current     bool           `json:"current"`
}

func (e *StateEvidence) finish() *StateEvidence {
	slices.Sort(e.Different)
	slices.Sort(e.Uncertain)
	e.Current = len(e.Different) == 0 && len(e.Uncertain) == 0 && len(e.IdentitiesDiffer) == 0 && len(e.Unread) == 0
	return e
}

// unproven says why a restore proves nothing. It names no more than a few entities.
func (e *StateEvidence) unproven() error {
	first := func(ids []string) string {
		if len(ids) > 5 {
			return strings.Join(ids[:5], ", ") + ", ..."
		}
		return strings.Join(ids, ", ")
	}
	return fmt.Errorf("source state not proven: different [%s], uncertain [%s], unread [%s], entries that differ %v; make a new backup",
		first(e.Different), first(e.Uncertain), first(e.Unread), e.IdentitiesDiffer)
}

// newEvidence starts with what the record itself leaves open. A copy made
// before this record existed is never current.
func (r *sourceRecord) newEvidence() *StateEvidence {
	out := &StateEvidence{Different: []string{}, Uncertain: []string{}, IdentitiesDiffer: map[string]int{}, Unread: []string{}}
	if r == nil {
		out.Unread = append(out.Unread, "source_state")
		return out
	}
	taken := r.TakenAt
	out.TakenAt = &taken
	out.Uncertain, out.Unread = append(out.Uncertain, r.Unclear...), append(out.Unread, r.Unread...)
	for _, kind := range identityKinds {
		if _, read := r.Identities[kind]; !read && !slices.Contains(out.Unread, kind) {
			out.Unread = append(out.Unread, kind)
		}
	}
	return out
}

// savedStates reads the values Core wrote for its next start and when.
func (a *archiveContents) savedStates() (map[string]shownState, time.Time, error) {
	var stored struct {
		Data []struct {
			State    shownState `json:"state"`
			LastSeen time.Time  `json:"last_seen"`
		} `json:"data"`
	}
	raw, ok := a.storage[restoreStateFile]
	if !ok {
		return nil, time.Time{}, errors.New("copy holds no saved states")
	}
	if err := json.Unmarshal(raw, &stored); err != nil {
		return nil, time.Time{}, err
	}
	out, saved := map[string]shownState{}, time.Time{}
	for _, item := range stored.Data {
		out[item.State.ID] = item.State
		if item.LastSeen.After(saved) {
			saved = item.LastSeen
		}
	}
	return out, saved.UTC(), nil
}

// copied compares the copy itself.
func (r *sourceRecord) copied(key sealer, contents *archiveContents) *StateEvidence {
	out := r.newEvidence()
	if r == nil {
		return out.finish()
	}
	identities, err := contents.identities()
	if err != nil {
		out.Unread = append(out.Unread, "copied_registries")
		return out.finish()
	}
	for _, kind := range identityKinds {
		source, read := r.Identities[kind]
		if !read {
			continue
		}
		copied := key.identities(kind, identities[kind])
		// Core writes its registries a little later, so an entry can also be in
		// the copy although the source had already dropped it.
		if n := max(absent(source, copied), absent(copied, source)); n > 0 {
			out.IdentitiesDiffer[kind] = n
		}
	}
	saved, savedAt, err := contents.savedStates()
	if err != nil {
		out.Unread = append(out.Unread, "copied_states")
		return out.finish()
	}
	if !savedAt.IsZero() {
		out.SavedAt = &savedAt
	}
	for id, want := range r.Values {
		state, ok := saved[id]
		switch {
		case ok && state.readable() && key.digest("value", id, state.value()) == want:
			out.Matching++
		case savedAt.After(r.TakenAt):
			// Core wrote again while the copy was made; nobody saw that value.
			out.Uncertain = append(out.Uncertain, id)
		default:
			out.Different = append(out.Different, id)
		}
	}
	out.NotCompared, out.Volatile = map[string]int{}, r.Others
	for id, state := range saved {
		if _, compared := r.Values[id]; compared || slices.Contains(r.Unclear, id) {
			continue
		}
		name := state.domain()
		if state.counts() {
			name += ":counter"
		}
		out.NotCompared[name]++
		out.Volatile = max(0, out.Volatile-1)
	}
	return out.finish()
}

// restored compares what a target shows after the restore. The target may know
// more than the source, but nothing of the source may be missing or different.
func (r *sourceRecord) restored(key sealer, identities nativeIdentities, states []shownState) *StateEvidence {
	out := r.newEvidence()
	if r == nil {
		return out.finish()
	}
	for kind, source := range r.Identities {
		if n := absent(source, key.identities(kind, identities[kind])); n > 0 {
			out.IdentitiesDiffer[kind] = n
		}
	}
	shown := map[string]shownState{}
	for _, state := range states {
		shown[state.ID] = state
	}
	for id, want := range r.Values {
		state, ok := shown[id]
		switch {
		case ok && !state.readable():
			out.Uncertain = append(out.Uncertain, id)
		case ok && key.digest("value", id, state.value()) == want:
			out.Matching++
		default:
			out.Different = append(out.Different, id)
		}
	}
	return out.finish()
}

// absent counts entries of want that got does not have.
func absent(want, got []string) int {
	present := make(map[string]bool, len(got))
	for _, item := range got {
		present[item] = true
	}
	n := 0
	for _, item := range want {
		if !present[item] {
			n++
		}
	}
	return n
}
