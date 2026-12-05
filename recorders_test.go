package pulse_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/cache"
	"go.laravel.com/db"
	"go.laravel.com/event"
	"go.laravel.com/httpclient"
	"go.laravel.com/laraveltest"
	"go.laravel.com/lottery"
	"go.laravel.com/queue"

	pulse "github.com/reusserdesign/laravel-go-pulse"
)

type entryRow struct {
	Timestamp int64  `db:"timestamp"`
	Type      string `db:"type"`
	Key       string `db:"key"`
	Value     *int64 `db:"value"`
}

func entries(t testing.TB, client *laraveltest.Client, typ string) []entryRow {
	t.Helper()
	rows, err := db.Table("pulse_entries").Select("timestamp", "type", "key", "value").Where("type", "=", typ).OrderBy("id").Get[entryRow](client.Context())
	if err != nil {
		t.Fatal(err)
	}

	return rows
}

func everything() laraveltest.Option {
	return laraveltest.Env(map[string]string{
		"PULSE_SLOW_REQUESTS_THRESHOLD":          "0",
		"PULSE_SLOW_QUERIES_THRESHOLD":           "0",
		"PULSE_SLOW_JOBS_THRESHOLD":              "0",
		"PULSE_SLOW_OUTGOING_REQUESTS_THRESHOLD": "0",
	})
}

func TestSlowRequestsAreRecordedByRouteAndHandler(t *testing.T) {
	client := newApp(t, nil, everything())
	client.Get("/users/42").AssertOK()
	client.Get("/missing").AssertNotFound()
	ingest(t, client)

	rows := entries(t, client, "slow_request")
	if len(rows) != 1 {
		t.Fatalf("got %+v, want the /users/{user} request only", rows)
	}
	want := `["GET","\/users\/{user}","github.com\/reusserdesign\/laravel-go-pulse_test.showUser"]`
	if rows[0].Key != want {
		t.Errorf("key %s, want %s", rows[0].Key, want)
	}
	if rows[0].Value == nil || rows[0].Timestamp != now.Unix() {
		t.Errorf("got %+v", rows[0])
	}
	if got := len(entries(t, client, "user_request")); got != 0 {
		t.Errorf("a guest's request was counted for a user")
	}
}

func TestRequestsUnderTheThresholdAreNotRecorded(t *testing.T) {
	client := newApp(t, nil)
	client.Get("/users/42").AssertOK()
	ingest(t, client)

	if got := len(entries(t, client, "slow_request")); got != 0 {
		t.Errorf("got %d slow requests, want none under 1000ms", got)
	}
}

func TestRequestThresholdsByPattern(t *testing.T) {
	pkg := pulse.New[User](func(cfg *pulse.Config) {
		cfg.Recorders.SlowRequests.Threshold.Patterns = []pulse.PatternThreshold{{Pattern: "#^/users#", Milliseconds: 0}}
	})
	client := newApp(t, pkg)
	client.Get("/users/42").AssertOK()
	client.Get("/fail")
	ingest(t, client)

	rows := entries(t, client, "slow_request")
	if len(rows) != 1 || !strings.Contains(rows[0].Key, "users") {
		t.Errorf("got %+v, want only /users under its own threshold", rows)
	}
}

func TestIgnoredRequestsAreNotRecorded(t *testing.T) {
	pkg := pulse.New[User](func(cfg *pulse.Config) {
		cfg.Recorders.SlowRequests.Ignore = append(cfg.Recorders.SlowRequests.Ignore, "#^/users#")
	})
	client := newApp(t, pkg, everything())
	client.Get("/users/42").AssertOK()
	client.Get("/pulse")
	ingest(t, client)

	if rows := entries(t, client, "slow_request"); len(rows) != 0 {
		t.Errorf("got %+v, want ignored requests and the dashboard left out", rows)
	}
}

func TestUserRequestsAreCountedForTheUser(t *testing.T) {
	client := newApp(t, nil, everything())
	user := createUser(t, client, "Taylor", "taylor@example.com")
	client.ActingAs(user).Get("/users/42").AssertOK()
	client.ActingAs(user).Get("/users/43").AssertOK()
	ingest(t, client)

	requests := entries(t, client, "user_request")
	if id := strconv.FormatInt(user.ID, 10); len(requests) != 2 || requests[0].Key != id {
		t.Errorf("got %+v, want two requests by user %s", requests, id)
	}
	if slow := entries(t, client, "slow_user_request"); len(slow) != 2 {
		t.Errorf("got %+v slow user requests, want 2", slow)
	}
}

func TestUsersMayBeRememberedForTokenRequests(t *testing.T) {
	client := newApp(t, nil)
	client.WithHeader("X-User", "99").Get("/api/token").AssertOK()
	client.Get("/api/token").AssertOK()
	ingest(t, client)

	if requests := entries(t, client, "user_request"); len(requests) != 1 || requests[0].Key != "99" {
		t.Errorf("got %+v, want one request by user 99", requests)
	}
}

func TestSamplingLeavesEventsOut(t *testing.T) {
	client := newApp(t, nil, everything(),
		laraveltest.Env(map[string]string{"PULSE_SLOW_REQUESTS_SAMPLE_RATE": "0.5"}),
		laraveltest.OptionFunc(func(_ testing.TB, o *laravel.Options) { o.Lottery = lottery.Fix(true, false, false) }),
	)
	client.Get("/users/1").AssertOK()
	client.Get("/users/2").AssertOK()
	ingest(t, client)

	if rows := entries(t, client, "slow_request"); len(rows) != 1 {
		t.Errorf("got %d slow requests, want the one the lottery picked", len(rows))
	}
}

func TestSlowQueriesAreRecordedWithTheirLocation(t *testing.T) {
	client := newApp(t, nil, everything())
	ctx := client.Context()
	if _, err := db.Exec(ctx, "select count(*) from users where name = ?", "Taylor"); err != nil {
		t.Fatal(err)
	}
	ingest(t, client)

	rows := entries(t, client, "slow_query")
	if len(rows) != 1 {
		t.Fatalf("got %+v, want the query and none of Pulse's own", rows)
	}
	key := strings.Replace(rows[0].Key, "$1", "?", 1) // PostgreSQL's placeholders
	if !strings.HasPrefix(key, `["select count(*) from users where name = ?","recorders_test.go:`) {
		t.Errorf("key %s", rows[0].Key)
	}
}

func TestSlowQueriesCanBeShortenedAndLeaveOutTheirLocation(t *testing.T) {
	client := newApp(t, nil, everything(), laraveltest.Env(map[string]string{
		"PULSE_SLOW_QUERIES_LOCATION":         "false",
		"PULSE_SLOW_QUERIES_MAX_QUERY_LENGTH": "10",
	}))
	if _, err := db.Exec(client.Context(), "select count(*) from users"); err != nil {
		t.Fatal(err)
	}
	ingest(t, client)

	rows := entries(t, client, "slow_query")
	if len(rows) != 1 || rows[0].Key != `["select cou...",null]` {
		t.Errorf("got %+v", rows)
	}
}

func TestQueriesInIgnoredContextsAreNotRecorded(t *testing.T) {
	client := newApp(t, nil, everything())
	if _, err := db.Exec(pulse.Ignore(client.Context()), "select 1"); err != nil {
		t.Fatal(err)
	}
	ingest(t, client)

	if rows := entries(t, client, "slow_query"); len(rows) != 0 {
		t.Errorf("got %+v", rows)
	}
}

func TestSlowOutgoingRequestsAreRecordedWithoutCredentials(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()
	pkg := pulse.New[User](func(cfg *pulse.Config) {
		cfg.Recorders.SlowOutgoingRequests.Groups = []pulse.Group{{Pattern: `#/repos/\d+#`, Replacement: "/repos/*"}}
	})
	client := newApp(t, pkg, everything())
	address := strings.Replace(server.URL, "http://", "http://user:secret@", 1)
	if _, err := httpclient.Get(client.Context(), address+"/repos/42"); err != nil {
		t.Fatal(err)
	}
	ingest(t, client)

	rows := entries(t, client, "slow_outgoing_request")
	want := `["GET","` + strings.ReplaceAll(server.URL, "/", `\/`) + `\/repos\/*"]`
	if len(rows) != 1 || rows[0].Key != want {
		t.Errorf("got %+v, want %s", rows, want)
	}
}

func TestFailedOutgoingRequestsAreRecorded(t *testing.T) {
	client := newApp(t, nil, everything())
	if _, err := httpclient.Get(client.Context(), "http://127.0.0.1:1/down"); err == nil {
		t.Fatal("the request to a closed port succeeded")
	}
	ingest(t, client)

	if rows := entries(t, client, "slow_outgoing_request"); len(rows) != 1 {
		t.Errorf("got %+v", rows)
	}
}

func TestCacheHitsAndMissesAreRecorded(t *testing.T) {
	client := newApp(t, nil)
	ctx := client.Context()
	if err := cache.Put(ctx, "user:1", "Taylor", time.Minute); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"user:1", "user:2", "illuminate:ignored", "job-exceptions:abc"} {
		if _, _, err := cache.Get[string](ctx, key); err != nil {
			t.Fatal(err)
		}
	}
	ingest(t, client)

	hits, misses := entries(t, client, "cache_hit"), entries(t, client, "cache_miss")
	if len(hits) != 1 || hits[0].Key != "user:1" {
		t.Errorf("hits %+v", hits)
	}
	if len(misses) != 2 || misses[0].Key != "user:2" || misses[1].Key != "job-exceptions:*" {
		t.Errorf("misses %+v, want user:2 and the grouped job-exceptions key", misses)
	}
}

func TestJobsAreRecordedForQueuesAndSlowJobs(t *testing.T) {
	client := newApp(t, nil, everything())
	ctx := client.Context()
	dispatch := func(e queue.JobProcessed) {
		if err := event.Dispatch(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	job := func(id, connection, name string) queue.JobInfo {
		return queue.JobInfo{ID: queue.JobID(id), Name: name, Connection: connection, Queue: "emails", Attempt: 1}
	}
	dispatch(queue.JobProcessed{Job: job("1", "database", "SendWelcome"), Outcome: queue.Succeeded, Duration: 1500 * time.Millisecond})
	dispatch(queue.JobProcessed{Job: job("2", "database", "SendWelcome"), Outcome: queue.Retrying, Duration: time.Second})
	dispatch(queue.JobProcessed{Job: job("3", "database", "SendWelcome"), Outcome: queue.Failed, Duration: time.Second})
	dispatch(queue.JobProcessed{Job: job("4", "sync", "SendWelcome"), Outcome: queue.Succeeded, Duration: time.Second})
	ingest(t, client)

	for typ, want := range map[string]int{"processed": 1, "released": 1, "failed": 1} {
		rows := aggregates(t, client, typ, "count", 60)
		if len(rows) != want || rows[0].Key != "database:emails" {
			t.Errorf("%s: got %+v", typ, rows)
		}
	}
	slow := entries(t, client, "slow_job")
	if len(slow) != 3 || slow[0].Key != "SendWelcome" || *slow[0].Value != 1500 {
		t.Errorf("slow jobs %+v, want the three that didn't run on sync", slow)
	}
}

func TestReportedErrorsAreRecordedAsExceptions(t *testing.T) {
	client := newApp(t, nil)
	client.Get("/fail").AssertStatus(http.StatusInternalServerError)
	ingest(t, client)

	rows := entries(t, client, "exception")
	if len(rows) != 1 || !strings.HasPrefix(rows[0].Key, `["*errors.errorString",`) {
		t.Fatalf("got %+v", rows)
	}
	if *rows[0].Value != now.Unix() {
		t.Errorf("value %d, want the time it happened", *rows[0].Value)
	}
}

func TestPanicsAreRecordedWhereTheyHappened(t *testing.T) {
	client := newApp(t, nil)
	client.Get("/panic").AssertStatus(http.StatusInternalServerError)
	ingest(t, client)

	rows := entries(t, client, "exception")
	if len(rows) != 1 || !strings.Contains(rows[0].Key, `helpers_test.go:`) {
		t.Errorf("got %+v, want the panic's line in helpers_test.go", rows)
	}
}

type paymentError struct{}

func (paymentError) Error() string { return "declined" }

func TestReportingAnErrorRecordsIt(t *testing.T) {
	pkg := pulse.New[User](func(cfg *pulse.Config) {
		cfg.Recorders.Exceptions.Ignore = []string{`/fsError$/`}
	})
	client := newApp(t, pkg, laraveltest.Env(map[string]string{"PULSE_EXCEPTIONS_LOCATION": "false"}))
	ctx := client.Context()
	pulse.From(ctx).Report(ctx, paymentError{})
	pulse.From(ctx).Report(ctx, &fsError{})
	ingest(t, client)

	rows := entries(t, client, "exception")
	if len(rows) != 1 || rows[0].Key != `["pulse_test.paymentError",null]` {
		t.Errorf("got %+v", rows)
	}
}

type fsError struct{}

func (*fsError) Error() string { return "missing" }

func TestRecordingCanBeStoppedFilteredAndIgnored(t *testing.T) {
	client := newApp(t, nil)
	ctx := client.Context()
	p := pulse.From(ctx)

	p.StopRecording()
	record(client, pulse.NewEntry("stopped", "a").Count())
	p.StartRecording()
	pulse.Record(pulse.Ignore(ctx), pulse.NewEntry("ignored", "a").Count())
	p.Filter(func(item pulse.Item) bool {
		e, ok := item.(pulse.Entry)

		return !ok || e.Key != "filtered"
	})
	record(client, pulse.NewEntry("kept", "filtered").Count())
	record(client, pulse.NewEntry("kept", "a").Count())
	p.Lazy(ctx, func(ctx context.Context) {
		pulse.Record(ctx, pulse.NewEntry("lazy", "a").Count())
	})
	if !p.WantsIngesting() {
		t.Fatal("nothing waits to be ingested")
	}
	if n := ingest(t, client); n != 2 {
		t.Errorf("ingested %d items, want the kept and the lazy entries", n)
	}
	for typ, want := range map[string]int{"stopped": 0, "ignored": 0, "kept": 1, "lazy": 1} {
		if got := len(entries(t, client, typ)); got != want {
			t.Errorf("%s: got %d entries, want %d", typ, got, want)
		}
	}

	record(client, pulse.NewEntry("flushed", "a").Count())
	p.Flush()
	if p.WantsIngesting() {
		t.Error("Flush left items")
	}
}

func TestDisablingPulseRecordsNothing(t *testing.T) {
	client := newApp(t, nil, everything(), laraveltest.Env(map[string]string{"PULSE_ENABLED": "false"}))
	client.Get("/users/1").AssertOK()
	record(client, pulse.NewEntry("type", "a").Count())
	if n := ingest(t, client); n != 0 {
		t.Errorf("ingested %d items", n)
	}
}

func TestAFullBufferIngestsWithoutWaiting(t *testing.T) {
	client := newApp(t, nil, laraveltest.Env(map[string]string{"PULSE_INGEST_BUFFER": "2"}))
	for range 3 {
		record(client, pulse.NewEntry("type", "a").Count())
	}
	deadline := time.Now().Add(5 * time.Second)
	for countRows(t, client, "pulse_entries", "type") < 3 {
		if time.Now().After(deadline) {
			t.Fatal("the full buffer wasn't ingested")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestTheTickIngests(t *testing.T) {
	client := newApp(t, nil)
	record(client, pulse.NewEntry("type", "a").Count())
	if err := client.Tick("pulse:ingest"); err != nil {
		t.Fatal(err)
	}
	if got := countRows(t, client, "pulse_entries", "type"); got != 1 {
		t.Errorf("got %d entries", got)
	}
}

func TestErrorsGoToTheHandler(t *testing.T) {
	failing := pulse.New[User]().WithIngest(func(pulse.Storage) pulse.Ingest { return failingIngest{} })
	client := newApp(t, failing)
	var handled []error
	pulse.From(client.Context()).HandleErrorsUsing(func(err error) { handled = append(handled, err) })
	record(client, pulse.NewEntry("type", "a").Count())
	if err := client.Tick("pulse:ingest"); err != nil {
		t.Fatal(err)
	}
	if len(handled) != 1 || !errors.Is(handled[0], errIngest) {
		t.Errorf("handled %v", handled)
	}
}

var errIngest = errors.New("ingest failed")

type failingIngest struct{}

func (failingIngest) Ingest(context.Context, []pulse.Item) error         { return errIngest }
func (failingIngest) Trim(context.Context) error                         { return nil }
func (failingIngest) Digest(context.Context, pulse.Storage) (int, error) { return 0, nil }
