package pulse

import (
	"fmt"
	"slices"
	"time"
)

// Aggregate is how stored entries are combined in each bucket of
// pulse_aggregates.
type Aggregate string

// The aggregates Pulse keeps, as PHP's Entry methods name them.
const (
	Count Aggregate = "count"
	Min   Aggregate = "min"
	Max   Aggregate = "max"
	Sum   Aggregate = "sum"
	Avg   Aggregate = "avg"
)

func (a Aggregate) valid() error {
	switch a {
	case Count, Min, Max, Sum, Avg:
		return nil
	}

	return fmt.Errorf("pulse: invalid aggregate type [%s], allowed types: [count, min, max, sum, avg]", string(a))
}

// Item is an [Entry] or a [Value]: something recorded for storage.
type Item interface {
	item()
}

// Entry is a recorded event, such as a slow request, stored in pulse_entries
// and aggregated in pulse_aggregates. Build one with [NewEntry], pick its
// aggregates, and hand it to [Pulse.Record]:
//
//	pulse.Record(ctx, pulse.NewEntry("user_sale", userID).WithValue(amount).Sum().Count())
//
// The methods return a changed copy, so an Entry is safe to build up
// anywhere.
type Entry struct {
	// Timestamp is when it happened, in Unix seconds. Zero means when it's
	// recorded.
	Timestamp int64
	// Type groups entries, such as slow_request.
	Type string
	// Key identifies what the entry is about, such as a route.
	Key string
	// Value is the entry's number, such as a duration in milliseconds, or
	// nil for an entry that's only counted.
	Value *int64

	aggregations []Aggregate
	onlyBuckets  bool
}

// NewEntry returns an entry of type typ for key, recorded at the time it's
// handed to [Pulse.Record].
func NewEntry(typ, key string) Entry {
	return Entry{Type: typ, Key: key}
}

func (Entry) item() {}

// WithValue returns e with value.
func (e Entry) WithValue(value int64) Entry {
	e.Value = &value

	return e
}

// At returns e as having happened at t.
func (e Entry) At(t time.Time) Entry {
	e.Timestamp = t.Unix()

	return e
}

func (e Entry) with(aggregate Aggregate) Entry {
	e.aggregations = append(slices.Clip(e.aggregations), aggregate)

	return e
}

// Count returns e counted in each bucket.
func (e Entry) Count() Entry { return e.with(Count) }

// Min returns e with its bucket's minimum value kept.
func (e Entry) Min() Entry { return e.with(Min) }

// Max returns e with its bucket's maximum value kept.
func (e Entry) Max() Entry { return e.with(Max) }

// Sum returns e with its value added to its bucket's.
func (e Entry) Sum() Entry { return e.with(Sum) }

// Avg returns e with its bucket's average value kept.
func (e Entry) Avg() Entry { return e.with(Avg) }

// OnlyBuckets returns e kept only in pulse_aggregates, not as a row of
// pulse_entries, for data such as server readings that's only graphed.
func (e Entry) OnlyBuckets() Entry {
	e.onlyBuckets = true

	return e
}

// Aggregations returns the aggregates e is kept in.
func (e Entry) Aggregations() []Aggregate {
	return slices.Clone(e.aggregations)
}

// IsOnlyBuckets reports whether e is kept only in pulse_aggregates.
func (e Entry) IsOnlyBuckets() bool {
	return e.onlyBuckets
}

func (e Entry) has(aggregate Aggregate) bool {
	return slices.Contains(e.aggregations, aggregate)
}

func (e Entry) value() int64 {
	if e.Value == nil {
		return 0
	}

	return *e.Value
}

// Value is a value that replaces any earlier one of the same type and key in
// pulse_values, such as a server's latest readings. Hand one to [Pulse.Set].
type Value struct {
	// Timestamp is when it was read, in Unix seconds. Zero means when it's
	// set.
	Timestamp int64
	Type      string
	Key       string
	Value     string
}

// NewValue returns a value of type typ for key.
func NewValue(typ, key, value string) Value {
	return Value{Type: typ, Key: key, Value: value}
}

func (Value) item() {}

// At returns v as read at t.
func (v Value) At(t time.Time) Value {
	v.Timestamp = t.Unix()

	return v
}
