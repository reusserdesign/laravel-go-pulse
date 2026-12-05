package pulse

import "time"

// SharedBeat is dispatched every second by pulse:check on every server, as
// in PHP. The Servers recorder listens to it; listen to it to record your
// own readings from each server.
type SharedBeat struct {
	// Time is when the beat happened.
	Time time.Time
	// Instance identifies the pulse:check process.
	Instance string
}

// IsolatedBeat is dispatched every second by pulse:check on only one server
// at a time, through a cache lock, as in PHP. Listen to it to record readings
// that every server would otherwise repeat, such as a queue's size.
type IsolatedBeat struct {
	// Time is when the beat happened.
	Time time.Time
}

// ExceptionReported asks the Exceptions recorder to record Err, as
// [Pulse.Report] does.
type ExceptionReported struct {
	Err error
}
