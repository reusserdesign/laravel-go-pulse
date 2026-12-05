// Package pulse gives at-a-glance insights into a Laravel for Go
// application's performance and usage, after Laravel Pulse: slow requests,
// slow queries, slow jobs, slow outgoing requests, exceptions, queue
// throughput, cache hits and misses, the servers' CPU, memory and disk, and
// the most active users, on a dashboard at /pulse.
//
// Install it in bootstrap/app.go for the application's user type, and hand
// it the hooks that Laravel for Go's options take:
//
//	pulse := pulse.New[models.User]()
//
//	return laravel.Options{
//		Packages:      []laravel.Package{pulse},
//		QueryListener: pulse.QueryListener,
//		HTTP:          pulse.HTTP,
//		Cache:         pulse.CacheStore(store),
//	}
//
// It keeps PHP's three tables, pulse_values, pulse_entries and
// pulse_aggregates, and their bucketed aggregates, so a PHP and a Go
// application can share one Pulse database.
package pulse

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/date"
	"go.laravel.com/db"
	"go.laravel.com/event"
	"go.laravel.com/lottery"
)

// Pulse records entries and values, buffers them, and ingests them, as PHP's
// Pulse facade does. Each application has one; find it with [From].
type Pulse struct {
	config    Config
	recorders *recorders
	storage   Storage
	ingest    Ingest
	users     UserResolver

	recording atomic.Bool
	ingesting atomic.Bool

	mu      sync.Mutex
	items   []Item
	lazy    []func(ctx context.Context)
	filters []func(Item) bool
	onError func(error)
}

// From returns the Pulse that ctx's application installed.
func From(ctx context.Context) *Pulse {
	return laravel.ServicesOf[*Pulse](ctx)
}

// Record records e with ctx's application's Pulse. See [Pulse.Record].
func Record(ctx context.Context, e Entry) {
	From(ctx).Record(ctx, e)
}

// Set sets v with ctx's application's Pulse. See [Pulse.Set].
func Set(ctx context.Context, v Value) {
	From(ctx).Set(ctx, v)
}

type ignoreKey struct{}

// Ignore returns ctx marked so Pulse records nothing done with it, as PHP's
// Pulse::ignore does for the code it runs:
//
//	err := importer.Run(pulse.Ignore(ctx))
//
// Pulse's own queries carry it.
func Ignore(ctx context.Context) context.Context {
	return context.WithValue(ctx, ignoreKey{}, true)
}

// Ignored reports whether ctx is marked by [Ignore].
func Ignored(ctx context.Context) bool {
	ignored, _ := ctx.Value(ignoreKey{}).(bool)

	return ignored
}

// Config returns the settings.
func (p *Pulse) Config() Config {
	return p.config
}

// Storage returns where Pulse keeps its data.
func (p *Pulse) Storage() Storage {
	return p.storage
}

// shouldRecord reports whether Pulse records what's done with ctx.
func (p *Pulse) shouldRecord(ctx context.Context) bool {
	return p.recording.Load() && !Ignored(ctx)
}

// Record buffers e until the next ingest. An entry without a timestamp is
// recorded at ctx's current time.
func (p *Pulse) Record(ctx context.Context, e Entry) {
	if !p.shouldRecord(ctx) {
		return
	}
	if e.Timestamp == 0 {
		e.Timestamp = clock(ctx).Unix()
	}
	p.buffer(ctx, e)
}

// Set buffers v until the next ingest. A value without a timestamp is set at
// ctx's current time.
func (p *Pulse) Set(ctx context.Context, v Value) {
	if !p.shouldRecord(ctx) {
		return
	}
	if v.Timestamp == 0 {
		v.Timestamp = clock(ctx).Unix()
	}
	p.buffer(ctx, v)
}

// Lazy runs record when Pulse next ingests, so work that decides what to
// record leaves the request's path.
func (p *Pulse) Lazy(ctx context.Context, record func(ctx context.Context)) {
	if !p.shouldRecord(ctx) {
		return
	}
	p.mu.Lock()
	p.lazy = append(p.lazy, record)
	p.mu.Unlock()
	p.ingestWhenOverBuffer(ctx)
}

func (p *Pulse) buffer(ctx context.Context, item Item) {
	p.mu.Lock()
	p.items = append(p.items, item)
	p.mu.Unlock()
	p.ingestWhenOverBuffer(ctx)
}

// ingestWhenOverBuffer ingests in the background once more than
// PULSE_INGEST_BUFFER items wait, so a busy process doesn't wait for the
// next flush.
func (p *Pulse) ingestWhenOverBuffer(ctx context.Context) {
	p.mu.Lock()
	over := len(p.items)+len(p.lazy) > max(p.config.Ingest.Buffer, 1)
	p.mu.Unlock()
	if !over || !p.ingesting.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer p.ingesting.Store(false)
		if _, err := p.Ingest(db.Concurrent(context.WithoutCancel(ctx))); err != nil {
			p.rescue(err)
		}
	}()
}

// Filter keeps only the items that keep returns true for, as PHP's
// Pulse::filter does.
func (p *Pulse) Filter(keep func(item Item) bool) *Pulse {
	p.mu.Lock()
	p.filters = append(p.filters, keep)
	p.mu.Unlock()

	return p
}

// StartRecording resumes recording after [Pulse.StopRecording].
func (p *Pulse) StartRecording() *Pulse {
	p.recording.Store(true)

	return p
}

// StopRecording stops recording anything until [Pulse.StartRecording].
func (p *Pulse) StopRecording() *Pulse {
	p.recording.Store(false)

	return p
}

// Flush drops everything waiting to be ingested.
func (p *Pulse) Flush() *Pulse {
	p.mu.Lock()
	p.items, p.lazy = nil, nil
	p.mu.Unlock()

	return p
}

// WantsIngesting reports whether anything waits to be ingested.
func (p *Pulse) WantsIngesting() bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	return len(p.items) > 0 || len(p.lazy) > 0
}

// HandleErrorsUsing passes the errors Pulse meets while recording and
// ingesting to handle. Pulse drops them otherwise, as in PHP, so it never
// breaks the application it watches.
func (p *Pulse) HandleErrorsUsing(handle func(err error)) *Pulse {
	p.mu.Lock()
	p.onError = handle
	p.mu.Unlock()

	return p
}

func (p *Pulse) rescue(err error) {
	if err == nil {
		return
	}
	p.mu.Lock()
	handle := p.onError
	p.mu.Unlock()
	if handle != nil {
		handle(err)
	}
}

// Ingest resolves lazy entries and hands everything waiting to the ingest,
// returning how many items it took. Now and then it trims old data too, by
// the 1 in 1,000 lottery.
func (p *Pulse) Ingest(ctx context.Context) (int, error) {
	ctx = Ignore(ctx)
	p.mu.Lock()
	lazy := p.lazy
	p.lazy = nil
	p.mu.Unlock()
	for _, record := range lazy {
		p.runLazy(ctx, record)
	}

	p.mu.Lock()
	items, filters := p.items, slices.Clone(p.filters)
	p.items = nil
	p.mu.Unlock()
	items = slices.DeleteFunc(items, func(item Item) bool {
		return slices.ContainsFunc(filters, func(keep func(Item) bool) bool { return !keep(item) })
	})
	if len(items) == 0 {
		return 0, nil
	}
	if err := p.ingest.Ingest(ctx, items); err != nil {
		return 0, err
	}
	odds := p.config.Ingest.TrimLottery
	if lottery.Odds(odds[0], odds[1]).Draw(ctx) {
		p.rescue(p.ingest.Trim(ctx))
	}

	return len(items), nil
}

// runLazy runs a lazy recorder with recording allowed: it records into the
// buffer that the running ingest has yet to take.
func (p *Pulse) runLazy(ctx context.Context, record func(ctx context.Context)) {
	defer func() {
		if recovered := recover(); recovered != nil {
			p.rescue(fmt.Errorf("pulse: a lazy recorder panicked: %v", recovered))
		}
	}()
	record(context.WithValue(ctx, ignoreKey{}, false))
}

// Digest moves what the ingest holds, such as the Redis stream, to storage.
func (p *Pulse) Digest(ctx context.Context) (int, error) {
	return p.ingest.Digest(Ignore(ctx), p.storage)
}

// tick ingests once a second in servers, workers and long-running commands,
// and once more as they shut down.
func (p *Pulse) tick(ctx context.Context) error {
	if !p.WantsIngesting() {
		return nil
	}
	_, err := p.Ingest(ctx)
	p.rescue(err)

	return nil
}

// Report records err as the Exceptions recorder records reported errors, by
// dispatching [ExceptionReported], as PHP's Pulse::report does.
func (p *Pulse) Report(ctx context.Context, err error) {
	if err == nil {
		return
	}
	p.rescue(event.Dispatch(ctx, ExceptionReported{Err: err}))
}

// Values returns the values of typ by key. See [Storage.Values].
func (p *Pulse) Values(ctx context.Context, typ string, keys ...string) (map[string]StoredValue, error) {
	return p.storage.Values(ctx, typ, keys...)
}

// Graph returns 60 points of each type's aggregate over interval. See
// [Storage.Graph].
func (p *Pulse) Graph(ctx context.Context, types []string, aggregate Aggregate, interval time.Duration) (Graph, error) {
	return p.storage.Graph(ctx, types, aggregate, interval)
}

// Aggregate returns the aggregates of typ's keys over interval. See
// [Storage.Aggregate].
func (p *Pulse) Aggregate(ctx context.Context, typ string, aggregates []Aggregate, interval time.Duration, order Order) ([]AggregateRow, error) {
	return p.storage.Aggregate(ctx, typ, aggregates, interval, order)
}

// AggregateTypes returns aggregate of each type for each key over interval.
// See [Storage.AggregateTypes].
func (p *Pulse) AggregateTypes(ctx context.Context, types []string, aggregate Aggregate, interval time.Duration, order Order) ([]TypesRow, error) {
	return p.storage.AggregateTypes(ctx, types, aggregate, interval, order)
}

// AggregateTotal returns aggregate of all of each type's keys over interval.
// See [Storage.AggregateTotal].
func (p *Pulse) AggregateTotal(ctx context.Context, types []string, aggregate Aggregate, interval time.Duration) (map[string]float64, error) {
	return p.storage.AggregateTotal(ctx, types, aggregate, interval)
}

// Trim deletes old data from storage.
func (p *Pulse) Trim(ctx context.Context) error {
	return p.storage.Trim(ctx)
}

// Purge deletes the data of types from storage, or all of it.
func (p *Pulse) Purge(ctx context.Context, types ...string) error {
	return p.storage.Purge(ctx, types...)
}

// clock returns ctx's application's time, which tests may freeze, or the
// system's time for a context without an application, such as a query that
// runs before the application starts.
func clock(ctx context.Context) (now time.Time) {
	defer func() {
		if recover() != nil {
			now = time.Now()
		}
	}()

	return date.Now(ctx)
}
