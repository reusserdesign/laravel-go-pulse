package pulse

import (
	"context"
	"crypto/md5"
	"encoding/json"
	"fmt"
	"math/big"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf16"

	"go.laravel.com/config"
	"go.laravel.com/lottery"
	"go.laravel.com/queue"
	"go.laravel.com/str"
	"go.laravel.com/web"
)

// recorders are the recorders' settings with their patterns compiled.
type recorders struct {
	basePath string

	cacheIgnore patterns
	cacheGroups groups

	exceptionsIgnore patterns
	queuesIgnore     patterns

	slowJobsIgnore    patterns
	slowJobsThreshold threshold

	outgoingIgnore    patterns
	outgoingGroups    groups
	outgoingThreshold threshold

	queriesIgnore    patterns
	queriesThreshold threshold

	requestsIgnore    patterns
	requestsThreshold threshold

	userJobsIgnore     patterns
	userRequestsIgnore patterns
}

func compileRecorders(cfg *RecordersConfig, basePath string) (*recorders, error) {
	r := &recorders{basePath: basePath}
	var err error
	compile := func(into *patterns, sources []string) {
		if err == nil {
			*into, err = compilePatterns(sources)
		}
	}
	compileThresholdInto := func(into *threshold, t Threshold) {
		if err == nil {
			*into, err = compileThreshold(t)
		}
	}
	compileGroupsInto := func(into *groups, sources []Group) {
		if err == nil {
			*into, err = compileGroups(sources)
		}
	}
	compile(&r.cacheIgnore, cfg.CacheInteractions.Ignore)
	compileGroupsInto(&r.cacheGroups, cfg.CacheInteractions.Groups)
	compile(&r.exceptionsIgnore, cfg.Exceptions.Ignore)
	compile(&r.queuesIgnore, cfg.Queues.Ignore)
	compile(&r.slowJobsIgnore, cfg.SlowJobs.Ignore)
	compileThresholdInto(&r.slowJobsThreshold, cfg.SlowJobs.Threshold)
	compile(&r.outgoingIgnore, cfg.SlowOutgoingRequests.Ignore)
	compileGroupsInto(&r.outgoingGroups, cfg.SlowOutgoingRequests.Groups)
	compileThresholdInto(&r.outgoingThreshold, cfg.SlowOutgoingRequests.Threshold)
	compile(&r.queriesIgnore, cfg.SlowQueries.Ignore)
	compileThresholdInto(&r.queriesThreshold, cfg.SlowQueries.Threshold)
	compile(&r.requestsIgnore, cfg.SlowRequests.Ignore)
	compileThresholdInto(&r.requestsThreshold, cfg.SlowRequests.Threshold)
	compile(&r.userJobsIgnore, cfg.UserJobs.Ignore)
	compile(&r.userRequestsIgnore, cfg.UserRequests.Ignore)

	return r, err
}

// sample reports whether this event is recorded at rate, as PHP's Sampling
// does with a lottery. Tests decide the draws with laravel.Options.Lottery.
func sample(ctx context.Context, rate float64) bool {
	switch {
	case rate >= 1:
		return true
	case rate <= 0:
		return false
	}
	const chances = 1_000_000

	return lottery.Odds(int(rate*chances), chances).Draw(ctx)
}

// sampleDeterministically reports whether seed is recorded at rate, deciding
// the same way for the same seed, so each of a job's events are sampled
// together.
func sampleDeterministically(seed string, rate float64) bool {
	sum := md5.Sum([]byte(seed))
	value, _ := new(big.Float).SetInt(new(big.Int).SetBytes(sum[:])).Float64()

	return value/(1<<64)/(1<<64) <= rate
}

// jsonKey encodes a key of several parts as PHP's json_encode does by
// default, escaping slashes and non-ASCII characters, so a key, and its
// key_hash, match the PHP package's.
func jsonKey(parts ...any) string {
	var b strings.Builder
	encoder := json.NewEncoder(&b)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(parts)

	var out strings.Builder
	for _, r := range strings.TrimSuffix(b.String(), "\n") {
		switch {
		case r == '/':
			out.WriteString(`\/`)
		case r < 0x80:
			out.WriteRune(r)
		case r > 0xFFFF:
			high, low := utf16.EncodeRune(r)
			fmt.Fprintf(&out, `\u%04x\u%04x`, high, low)
		default:
			fmt.Fprintf(&out, `\u%04x`, r)
		}
	}

	return out.String()
}

func milliseconds(d time.Duration) int64 {
	return d.Milliseconds()
}

// recordRequest is the SlowRequests and UserRequests recorders, at the end
// of each request that matched a route.
func (p *Pulse) recordRequest(r *web.Request, startedAt time.Time, duration time.Duration, userID string) {
	route := r.Route()
	if route.URI == "" || !p.shouldRecord(r) {
		return
	}
	cfg := &p.config.Recorders
	path := route.Domain + "/" + strings.TrimPrefix(route.URI, "/")
	via := route.Handler

	if cfg.SlowRequests.Enabled && sample(r, cfg.SlowRequests.SampleRate) &&
		!p.recorders.requestsIgnore.match(path) && !p.recorders.requestsThreshold.under(milliseconds(duration), path) {
		p.Record(r, NewEntry("slow_request", jsonKey(r.Method, path, via)).WithValue(milliseconds(duration)).At(startedAt).Max().Count())
		if userID != "" {
			p.Record(r, NewEntry("slow_user_request", userID).At(startedAt).Count())
		}
	}

	if cfg.UserRequests.Enabled && userID != "" && sample(r, cfg.UserRequests.SampleRate) && !p.recorders.userRequestsIgnore.match(path) {
		p.Record(r, NewEntry("user_request", userID).At(startedAt).Count())
	}
}

// recordQuery is the SlowQueries recorder.
func (p *Pulse) recordQuery(ctx context.Context, sql string, duration time.Duration) {
	cfg := &p.config.Recorders.SlowQueries
	if !cfg.Enabled || !p.shouldRecord(ctx) {
		return
	}
	if transactional(sql) {
		return
	}
	ms := milliseconds(duration)
	if !sample(ctx, cfg.SampleRate) || p.recorders.queriesIgnore.match(sql) || p.recorders.queriesThreshold.under(ms, sql) {
		return
	}
	var location any
	if cfg.Location {
		location = p.recorders.location(callers(3))
	}
	if cfg.MaxQueryLength > 0 {
		sql = str.Limit(sql, cfg.MaxQueryLength)
	}
	startedAt := clock(ctx).Add(-duration)
	p.Record(ctx, NewEntry("slow_query", jsonKey(sql, location)).WithValue(ms).At(startedAt).Max().Count())
}

// transactional reports whether sql begins, commits or rolls back a
// transaction, which Laravel for Go's listener sees but PHP's QueryExecuted
// doesn't.
func transactional(sql string) bool {
	statement := strings.ToLower(strings.TrimSpace(sql))
	for _, prefix := range []string{"begin", "commit", "rollback", "savepoint", "release savepoint", "start transaction"} {
		if strings.HasPrefix(statement, prefix) {
			return true
		}
	}

	return false
}

// recordOutgoing is the SlowOutgoingRequests recorder.
func (p *Pulse) recordOutgoing(ctx context.Context, method string, uri *url.URL, duration time.Duration) {
	cfg := &p.config.Recorders.SlowOutgoingRequests
	if !cfg.Enabled || !p.shouldRecord(ctx) {
		return
	}
	address := normalizeURL(uri)
	ms := milliseconds(duration)
	if !sample(ctx, cfg.SampleRate) || p.recorders.outgoingIgnore.match(address) || p.recorders.outgoingThreshold.under(ms, address) {
		return
	}
	p.Record(ctx, NewEntry("slow_outgoing_request", jsonKey(method, p.recorders.outgoingGroups.apply(address))).WithValue(ms).Max().Count())
}

// normalizeURL leaves credentials out of a URL, as PHP's normalizeUrl does.
func normalizeURL(uri *url.URL) string {
	if uri == nil {
		return ""
	}
	if uri.User == nil {
		return uri.String()
	}
	clean := *uri
	clean.User = nil

	return clean.String()
}

// recordCache is the CacheInteractions recorder.
func (p *Pulse) recordCache(ctx context.Context, key string, hit bool) {
	cfg := &p.config.Recorders.CacheInteractions
	if !cfg.Enabled || !p.shouldRecord(ctx) {
		return
	}
	if !sample(ctx, cfg.SampleRate) || p.recorders.cacheIgnore.match(key) {
		return
	}
	typ := "cache_miss"
	if hit {
		typ = "cache_hit"
	}
	p.Record(ctx, NewEntry(typ, p.recorders.cacheGroups.apply(key)).Count())
}

// recordJob is the Queues and SlowJobs recorders, after each attempt of a
// job on a worker.
func (p *Pulse) recordJob(ctx context.Context, e queue.JobProcessed) error {
	if e.Job.Connection == "sync" || !p.shouldRecord(ctx) {
		return nil
	}
	cfg := &p.config.Recorders
	now := clock(ctx)

	if cfg.Queues.Enabled && sampleDeterministically(string(e.Job.ID), cfg.Queues.SampleRate) && !p.recorders.queuesIgnore.match(e.Job.Name) {
		typ := ""
		switch e.Outcome {
		case queue.Succeeded, queue.Deleted, queue.MissingModels:
			typ = "processed"
		case queue.Released, queue.Retrying:
			typ = "released"
		case queue.Failed:
			typ = "failed"
		}
		if typ != "" {
			name := e.Job.Queue
			if name == "" {
				name = defaultQueue(ctx, e.Job.Connection)
			}
			p.Record(ctx, NewEntry(typ, e.Job.Connection+":"+name).At(now).Count().OnlyBuckets())
		}
	}

	if cfg.SlowJobs.Enabled && e.Outcome != queue.Debounced && sample(ctx, cfg.SlowJobs.SampleRate) &&
		!p.recorders.slowJobsIgnore.match(e.Job.Name) && !p.recorders.slowJobsThreshold.under(milliseconds(e.Duration), e.Job.Name) {
		p.Record(ctx, NewEntry("slow_job", e.Job.Name).WithValue(milliseconds(e.Duration)).At(now).Max().Count())
	}

	return nil
}

// defaultQueue returns a connection's queue, or default.
func defaultQueue(ctx context.Context, connection string) (name string) {
	defer func() {
		if recover() != nil {
			name = "default"
		}
	}()
	if c, ok := config.From(ctx).Queue.Connections[connection]; ok && c.Queue != "" {
		return c.Queue
	}

	return "default"
}

// recordException is the Exceptions recorder, for each reported error.
func (p *Pulse) recordException(ctx context.Context, err error) {
	cfg := &p.config.Recorders.Exceptions
	if err == nil || !cfg.Enabled || !p.shouldRecord(ctx) {
		return
	}
	class := errorType(err)
	if !sample(ctx, cfg.SampleRate) || p.recorders.exceptionsIgnore.match(class) {
		return
	}
	var location any
	if cfg.Location {
		location = p.recorders.errorLocation(err)
	}
	now := clock(ctx).Unix()
	p.Record(ctx, NewEntry("exception", jsonKey(class, location)).WithValue(now).Max().Count())
}

// errorType names an error's type as Laravel for Go's logs do: its %T,
// looking through fmt.Errorf's wrapping.
func errorType(err error) string {
	for {
		kind := fmt.Sprintf("%T", err)
		cause := unwrap(err)
		if (kind != "*fmt.wrapError" && kind != "*web.Error") || cause == nil {
			return kind
		}
		err = cause
	}
}

func unwrap(err error) error {
	u, ok := err.(interface{ Unwrap() error })
	if !ok {
		return nil
	}

	return u.Unwrap()
}

// errorLocation finds where err happened: the first application frame of a
// panic's stack, or else of the stack that reported it.
func (r *recorders) errorLocation(err error) string {
	for e := err; e != nil; e = unwrap(e) {
		if panicked, ok := e.(*web.PanicError); ok {
			if location := r.stackLocation(string(panicked.Stack)); location != "" {
				return location
			}
		}
	}

	return r.location(callers(3))
}

// internal reports whether a function belongs to the runtime, Laravel for
// Go, Pulse, a database driver or the standard library's plumbing, so a
// location skips it.
func internal(function string) bool {
	for _, prefix := range []string{
		"runtime.", "runtime/", "testing.", "reflect.", "sync.", "database/sql.", "net/http.", "net/url.",
		"go.laravel.com/", "github.com/reusserdesign/laravel-go-pulse.", "github.com/reusserdesign/laravel-go-pulse/",
		"github.com/jackc/", "github.com/go-sql-driver/", "modernc.org/", "github.com/redis/",
	} {
		if strings.HasPrefix(function, prefix) {
			return true
		}
	}

	return false
}

func callers(skip int) []runtime.Frame {
	pcs := make([]uintptr, 64)
	pcs = pcs[:runtime.Callers(skip, pcs)]
	frames := runtime.CallersFrames(pcs)
	var all []runtime.Frame
	for {
		frame, more := frames.Next()
		all = append(all, frame)
		if !more {
			return all
		}
	}
}

// location formats the first frame outside internal code as file:line,
// relative to the application's base path.
func (r *recorders) location(frames []runtime.Frame) string {
	for _, frame := range frames {
		if frame.File == "" || internal(frame.Function) {
			continue
		}

		return r.formatLocation(frame.File, frame.Line)
	}

	return ""
}

// stackLocation finds the first application frame in a stack trace as
// runtime/debug.Stack writes it.
func (r *recorders) stackLocation(stack string) string {
	lines := strings.Split(stack, "\n")
	for i := 0; i+1 < len(lines); i++ {
		function := lines[i]
		if function == "" || strings.HasPrefix(function, "\t") || strings.HasPrefix(function, "goroutine ") {
			continue
		}
		if paren := strings.LastIndexByte(function, '('); paren > 0 {
			function = function[:paren]
		}
		if internal(function) || function == "panic" {
			continue
		}
		place := strings.TrimSpace(lines[i+1])
		if space := strings.LastIndexByte(place, ' '); space > 0 {
			place = place[:space]
		}
		file, line, ok := strings.Cut(place, ":")
		if !ok {
			continue
		}
		if colon := strings.LastIndexByte(place, ':'); colon > 0 {
			file, line = place[:colon], place[colon+1:]
		}

		return r.formatLocationText(file, line)
	}

	return ""
}

func (r *recorders) formatLocation(file string, line int) string {
	return r.formatLocationText(file, fmt.Sprint(line))
}

func (r *recorders) formatLocationText(file, line string) string {
	if r.basePath != "" {
		if rel, err := filepath.Rel(r.basePath, file); err == nil && !strings.HasPrefix(rel, "..") {
			file = filepath.ToSlash(rel)
		}
	}

	return file + ":" + line
}
