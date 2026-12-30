package guardfacts

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

type freshness string

const (
	freshnessFresh freshness = "fresh"
	freshnessStale freshness = "stale"
	freshnessNone  freshness = "none"
)

func freshnessOf(observedAt *time.Time, maxAge time.Duration, now time.Time, expiresAt *time.Time) freshness {
	if expiresAt != nil && !expiresAt.IsZero() && !expiresAt.UTC().After(now) {
		return freshnessStale
	}
	if observedAt == nil || observedAt.IsZero() {
		if expiresAt != nil && !expiresAt.IsZero() {
			return freshnessFresh
		}
		return freshnessNone
	}
	obs := observedAt.UTC()
	if obs.Sub(now) > futureClockMargin {
		return freshnessNone
	}
	if now.Sub(obs) <= maxAge {
		return freshnessFresh
	}
	return freshnessStale
}

func heartbeatFreshness(in Input, now time.Time) (freshness, *time.Time, *time.Time) {
	if in.Connection == nil || in.Connection.LastHeartbeatAt == nil || in.Connection.LastHeartbeatAt.IsZero() {
		return freshnessNone, nil, nil
	}
	obs := in.Connection.LastHeartbeatAt.UTC()
	exp := obs.Add(HeartbeatMaxAge)
	return freshnessOf(&obs, HeartbeatMaxAge, now, nil), &obs, &exp
}

// ParsePolicyAge parses a policy age as positive seconds, a Go duration
// ("24h", "1h30m"), or an ISO 8601 duration ("PT36H", "P35D").
func ParsePolicyAge(raw string) (time.Duration, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, false
	}
	if secs, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		if secs > 0 {
			return time.Duration(secs) * time.Second, true
		}
		return 0, false
	}
	if d, ok := parseISODuration(trimmed); ok {
		return d, true
	}
	if d, err := time.ParseDuration(trimmed); err == nil && d > 0 {
		return d, true
	}
	return 0, false
}

var isoDurationPattern = regexp.MustCompile(`(?i)^P(?:(\d+)D)?(?:T(?:(\d+)H)?(?:(\d+)M)?(?:(\d+)S)?)?$`)

func parseISODuration(raw string) (time.Duration, bool) {
	if len(raw) <= 1 || strings.EqualFold(raw, "PT") {
		return 0, false
	}
	m := isoDurationPattern.FindStringSubmatch(raw)
	if m == nil {
		return 0, false
	}
	days, _ := strconv.ParseInt(m[1], 10, 64)
	hours, _ := strconv.ParseInt(m[2], 10, 64)
	mins, _ := strconv.ParseInt(m[3], 10, 64)
	secs, _ := strconv.ParseInt(m[4], 10, 64)
	total := days*86400 + hours*3600 + mins*60 + secs
	if total <= 0 {
		return 0, false
	}
	return time.Duration(total) * time.Second, true
}

type factOption func(*Fact)

func makeFact(key FactKey, state FactState, reason Message, opts ...factOption) Fact {
	f := Fact{
		Key:     key,
		State:   state,
		Reason:  reason,
		Details: []Message{},
	}
	for _, opt := range opts {
		opt(&f)
	}
	if f.Details == nil {
		f.Details = []Message{}
	}
	return f
}

func withObserved(at *time.Time) factOption {
	return func(f *Fact) { f.ObservedAt = utcPtr(at) }
}

func withExpires(at *time.Time) factOption {
	return func(f *Fact) { f.ExpiresAt = utcPtr(at) }
}

func withReduced() factOption {
	return func(f *Fact) { f.Reduced = true }
}

func withNext(m Message) factOption {
	return func(f *Fact) { f.Next = &m }
}

func withDetails(d []Message) factOption {
	return func(f *Fact) {
		if len(d) > 0 {
			f.Details = append([]Message(nil), d...)
		}
	}
}

func msg(id string, params map[string]any) Message {
	if len(params) == 0 {
		return Message{ID: id}
	}
	return Message{ID: id, Params: params}
}

func reasonCodeDetail(code string) []Message {
	trimmed := strings.TrimSpace(code)
	if trimmed == "" {
		return nil
	}
	return []Message{msg("guard.detail.reasonCode", map[string]any{"code": trimmed})}
}

func normalized(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

func utcPtr(t *time.Time) *time.Time {
	if t == nil || t.IsZero() {
		return nil
	}
	utc := t.UTC()
	return &utc
}

func earliestTime(values ...*time.Time) *time.Time {
	var valid []time.Time
	for _, v := range values {
		if v != nil && !v.IsZero() {
			valid = append(valid, v.UTC())
		}
	}
	if len(valid) == 0 {
		return nil
	}
	sort.Slice(valid, func(i, j int) bool { return valid[i].Before(valid[j]) })
	t := valid[0]
	return &t
}
