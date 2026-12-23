package controlplane

import (
	"strings"
	"time"
	_ "time/tzdata" // Keep named zones available in minimal container images.
)

// UpdateWindow is a weekly interval in the owner's time zone. Days use ISO
// weekdays, so Monday is 1 and Sunday is 7. An overnight interval belongs to
// the day on which it starts. Times are local, zero-padded HH:mm values.
type UpdateWindow struct {
	Days     []int  `json:"days"`
	Start    string `json:"start"`
	End      string `json:"end"`
	TimeZone string `json:"time_zone"`
}

func windowMinute(value string) (int, bool) {
	if len(value) != 5 || value[2] != ':' || value[0] < '0' || value[0] > '9' ||
		value[1] < '0' || value[1] > '9' || value[3] < '0' || value[3] > '9' || value[4] < '0' || value[4] > '9' {
		return 0, false
	}
	hour := int(value[0]-'0')*10 + int(value[1]-'0')
	minute := int(value[3]-'0')*10 + int(value[4]-'0')
	return hour*60 + minute, hour < 24 && minute < 60
}

func windowLocation(name string) (*time.Location, bool) {
	// Do not allow the process-local zone, absolute paths or zoneinfo traversal.
	if name != "UTC" && !strings.Contains(name, "/") {
		return nil, false
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || part == "." || part == ".." {
			return nil, false
		}
		for _, c := range part {
			if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '+') {
				return nil, false
			}
		}
	}
	location, err := time.LoadLocation(name)
	return location, err == nil
}

// Valid reports whether the schedule is unambiguous and uses a known zone.
func (w *UpdateWindow) Valid() bool {
	if w == nil || len(w.Days) == 0 || len(w.Days) > 7 {
		return false
	}
	previous := 0
	for _, day := range w.Days {
		if day <= previous || day > 7 {
			return false
		}
		previous = day
	}
	start, startOK := windowMinute(w.Start)
	end, endOK := windowMinute(w.End)
	_, zoneOK := windowLocation(w.TimeZone)
	return startOK && endOK && start != end && zoneOK
}

// windowInstant resolves a wall clock value only when exactly one instant has
// those local fields. Missing and repeated times during a clock change fail.
func windowInstant(date time.Time, minute int, location *time.Location) (time.Time, bool) {
	wall := time.Date(date.Year(), date.Month(), date.Day(), minute/60, minute%60, 0, 0, time.UTC)
	from, through := wall.Add(-72*time.Hour), wall.Add(72*time.Hour)
	offsets := map[int]bool{}
	for cursor := from; !cursor.After(through); {
		_, offset := cursor.In(location).Zone()
		offsets[offset] = true
		_, boundary := cursor.In(location).ZoneBounds()
		if boundary.IsZero() || !boundary.After(cursor) || boundary.After(through) {
			break
		}
		cursor = boundary
	}
	var result time.Time
	matches := 0
	for offset := range offsets {
		candidate := wall.Add(-time.Duration(offset) * time.Second)
		local := candidate.In(location)
		if local.Year() == date.Year() && local.Month() == date.Month() && local.Day() == date.Day() &&
			local.Hour() == minute/60 && local.Minute() == minute%60 && local.Second() == 0 {
			result = candidate.UTC()
			matches++
		}
	}
	return result, matches == 1
}

// Next returns the active or next scheduled interval, expressed in UTC. A
// slot with an ambiguous or missing endpoint, or a time-zone transition within
// it, is skipped. The interval is inclusive at the start and exclusive at the
// end. The search covers a year to account for skipped transition-week slots.
func (w *UpdateWindow) Next(now time.Time) (start, end time.Time, ok bool) {
	if !w.Valid() {
		return time.Time{}, time.Time{}, false
	}
	location, _ := windowLocation(w.TimeZone)
	startMinute, _ := windowMinute(w.Start)
	endMinute, _ := windowMinute(w.End)
	local := now.In(location)
	today := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
	for dayOffset := -1; dayOffset <= 370; dayOffset++ {
		date := today.AddDate(0, 0, dayOffset)
		weekday := (int(date.Weekday())+6)%7 + 1
		selected := false
		for _, day := range w.Days {
			selected = selected || day == weekday
		}
		if !selected {
			continue
		}
		endDate := date
		if endMinute < startMinute {
			endDate = date.AddDate(0, 0, 1)
		}
		begin, beginOK := windowInstant(date, startMinute, location)
		finish, finishOK := windowInstant(endDate, endMinute, location)
		if !beginOK || !finishOK || !finish.After(begin) || !finish.After(now) {
			continue
		}
		_, boundary := begin.In(location).ZoneBounds()
		if !boundary.IsZero() && boundary.Before(finish) {
			continue
		}
		return begin, finish, true
	}
	return time.Time{}, time.Time{}, false
}

// Active returns the current interval only while its UTC bounds contain now.
func (w *UpdateWindow) Active(now time.Time) (start, end time.Time, ok bool) {
	start, end, ok = w.Next(now)
	if !ok || now.Before(start) {
		return time.Time{}, time.Time{}, false
	}
	return start, end, true
}
