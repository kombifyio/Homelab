package homeassistant

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"
)

const (
	// orderSent bounds how long after its record a request may still be sent.
	orderSent = time.Minute
	// targetStep is the same for preparing a target and for an upload.
	targetStep = 10 * time.Minute
	// orderArrival is far longer than a sent request stays under way and than the
	// clocks of two servers differ.
	orderArrival = 5 * time.Minute
)

// orders are the changes of one instance, one after the other. The newest holds
// the instance. Each effect is recorded in that order first, and a later order
// changes the same record to take its place. So of two callers, also on two
// servers, only one goes on, and an order that lost its place never acts again.
type orders struct {
	custody OperationCustody
	place   func(int) string
}

func moment(at time.Time) string { return at.UTC().Format(time.RFC3339Nano) }

// errPassed is final for an operation: it never gets its place back.
var errPassed = fmt.Errorf("%w: a later order took its place", ErrOutcomeUncertain)

// waits says that an earlier order still holds the place.
func waits(err error) bool { return errors.Is(err, ErrOutcomeUncertain) && !errors.Is(err, errPassed) }

// newest answers the last order, and whether this operation ever had one.
func (o orders) newest(ctx context.Context, operation string) (n int, last map[string]any, had bool, err error) {
	for n = -1; ; n++ {
		next, found, err := o.custody.Lookup(ctx, o.place(n+1))
		if err != nil || !found {
			return n, last, had, err
		}
		last, had = next, had || str(next, "operation") == operation
	}
}

// ended says that nothing of the last order can still arrive and that it was
// seen to finish or over knows that it no longer runs. A lost or refused answer
// does not say so: an update takes longer than Core waits for it. Once a cutover
// began, the finished restore says nothing any more and only over does.
func ended(last map[string]any, over func(last map[string]any) bool) bool {
	if last == nil {
		return true
	}
	until, err := time.Parse(time.RFC3339Nano, str(last, "until"))
	return err == nil && time.Now().After(until) && (last["finished"] == true && last["cutover"] != true || over(last))
}

// admit gives the operation the next place and writes its own record in the same
// step. Only the one caller that did so is told that it won, and only that one may
// act on it. Every other caller of an operation that has the newest place gets the
// record as it was written, to compare with what it asks for.
func (o orders) admit(ctx context.Context, operation string, window time.Duration, record map[string]any, over func(last map[string]any) bool) (stored map[string]any, won bool, err error) {
	n, last, had, err := o.newest(ctx, operation)
	if err != nil {
		return nil, false, err
	}
	if had {
		if err = o.held(last, operation); err != nil {
			return nil, false, err
		}
		stored, had, err = o.custody.Lookup(ctx, operation)
		if err == nil && !had {
			err = ErrOutcomeUncertain
		}
		return stored, false, err
	}
	if !ended(last, over) {
		return nil, false, ErrOutcomeUncertain
	}
	now := time.Now()
	order := map[string]any{"operation": operation, "ordered_at": moment(now), "until": moment(now.Add(window + orderArrival))}
	for _, field := range []string{"target", "version"} {
		if record[field] != nil {
			order[field] = record[field]
		}
	}
	added := map[string]map[string]any{o.place(n + 1): order, operation: record}
	before, passed := "", map[string]any(nil)
	if last != nil {
		before, passed = o.place(n), maps.Clone(last)
		passed["passed"] = true
	}
	won, err = o.custody.Advance(ctx, before, last, passed, added)
	if err == nil && !won {
		err = ErrOutcomeUncertain
	}
	return record, won, err
}

func (o orders) held(last map[string]any, operation string) error {
	if str(last, "operation") != operation || last["sealed"] == true || last["passed"] == true {
		return errPassed
	}
	return nil
}

// checkHeld reads whether this operation still has the newest place without
// modifying the record.
func (o orders) checkHeld(ctx context.Context, operation string) error {
	_, last, _, err := o.newest(ctx, operation)
	if err != nil {
		return err
	}
	return o.held(last, operation)
}

// step records one more effect of an order that still has its place, together
// with the claim and the marks of that effect. Only then may it happen, within the
// window. An overlapping step may have longer: the time only ever moves on.
func (o orders) step(ctx context.Context, operation string, window time.Duration, claim string, marks ...string) (context.Context, context.CancelFunc, error) {
	added := map[string]map[string]any{}
	if claim != "" {
		added[claim] = map[string]any{}
	}
	edit := func(order map[string]any) {
		until := time.Now().Add(window + orderArrival)
		if known, err := time.Parse(time.RFC3339Nano, str(order, "until")); err != nil || until.After(known) {
			order["until"] = moment(until)
		}
		for _, mark := range marks {
			order[mark] = true
		}
	}
	won, err := o.change(ctx, operation, added, edit)
	// Another caller of this operation may have changed the record in between. The
	// place is read again each time; a claim that exists stays lost.
	for again := 0; err == nil && !won && claim == "" && again < 5; again++ {
		won, err = o.change(ctx, operation, added, edit)
	}
	if err == nil && !won && claim == "" {
		return nil, nil, fmt.Errorf("%w: other callers of this operation change its record", ErrUnavailable)
	}
	if err == nil && !won {
		err = ErrOutcomeUncertain
	}
	if err != nil {
		return nil, nil, err
	}
	bounded, cancel := context.WithTimeout(ctx, window)
	return bounded, cancel, nil
}

// finish records that this operation was seen to finish. Another caller of it may
// still have a request under way, so the time until it arrived stays.
func (o orders) finish(ctx context.Context, operation string) error {
	_, last, _, err := o.newest(ctx, operation)
	if err != nil || last["finished"] == true || o.held(last, operation) != nil {
		return err
	}
	_, err = o.change(ctx, operation, nil, func(order map[string]any) {
		order["finished"] = true
	})
	return err
}

func (o orders) change(ctx context.Context, operation string, added map[string]map[string]any, edit func(map[string]any)) (bool, error) {
	n, last, _, err := o.newest(ctx, operation)
	if err != nil {
		return false, err
	}
	if err = o.held(last, operation); err != nil {
		return false, err
	}
	next := maps.Clone(last)
	edit(next)
	return o.custody.Advance(ctx, o.place(n), last, next, added)
}
