package pulse_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	laravel "go.laravel.com"
	"go.laravel.com/cache"
	"go.laravel.com/event"
	"go.laravel.com/laraveltest"

	pulse "github.com/reusserdesign/laravel-go-pulse"
)

func servers(cpu int) *pulse.Package[User] {
	return pulse.New[User](func(cfg *pulse.Config) {
		cfg.Recorders.Servers.ServerName = "Web 1"
		cfg.Recorders.Servers.Directories = []string{"/", "/does/not/exist"}
		cfg.Recorders.Servers.DetectCPU = func() (int, error) { return cpu, nil }
		cfg.Recorders.Servers.DetectMemory = func() (int, int, error) { return 8192, 1024, nil }
	})
}

func TestCheckRecordsTheServer(t *testing.T) {
	client := newApp(t, servers(37))
	client.Command("pulse:check --once").AssertSuccessful()

	values, err := pulse.From(client.Context()).Values(client.Context(), "system")
	if err != nil {
		t.Fatal(err)
	}
	var system struct {
		Name        string `json:"name"`
		CPU         int    `json:"cpu"`
		MemoryUsed  int    `json:"memory_used"`
		MemoryTotal int    `json:"memory_total"`
		Storage     []struct {
			Directory   string
			Total, Used int
		} `json:"storage"`
	}
	if err := json.Unmarshal([]byte(values["web-1"].Value), &system); err != nil {
		t.Fatalf("%v in %+v", err, values)
	}
	if system.Name != "Web 1" || system.CPU != 37 || system.MemoryUsed != 1024 || system.MemoryTotal != 8192 {
		t.Errorf("got %+v", system)
	}
	if len(system.Storage) != 1 || system.Storage[0].Directory != "/" || system.Storage[0].Total <= 0 {
		t.Errorf("storage %+v, want only the directory that exists", system.Storage)
	}
	if rows := aggregates(t, client, "cpu", "avg", 60); len(rows) != 1 || rows[0].Value != 37 {
		t.Errorf("cpu %+v", rows)
	}
	if rows := aggregates(t, client, "memory", "avg", 60); len(rows) != 1 || rows[0].Value != 1024 {
		t.Errorf("memory %+v", rows)
	}
}

func TestServersAreThrottledForEachProcess(t *testing.T) {
	client := newApp(t, servers(10))
	ctx := client.Context()
	beat := pulse.SharedBeat{Time: now, Instance: "a"}
	for _, e := range []pulse.SharedBeat{beat, beat, {Time: now.Add(15 * time.Second), Instance: "a"}, {Time: now, Instance: "b"}} {
		if err := event.Dispatch(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	if n := ingest(t, client); n != 9 {
		t.Errorf("ingested %d items, want 3 readings of a cpu, memory and system value", n)
	}
}

func TestCheckDispatchesTheIsolatedBeat(t *testing.T) {
	var beats int
	var mu sync.Mutex
	client := newApp(t, servers(1), laraveltest.OptionFunc(func(_ testing.TB, o *laravel.Options) {
		o.Listeners = append(o.Listeners, laravel.Listen(func(context.Context, pulse.IsolatedBeat) error {
			mu.Lock()
			beats++
			mu.Unlock()

			return nil
		}))
	}))
	client.Command("pulse:check --once").AssertSuccessful()
	if beats != 1 {
		t.Errorf("got %d isolated beats", beats)
	}
}

func TestRestartSignalsTheCommands(t *testing.T) {
	client := newApp(t, nil)
	client.Command("pulse:restart").AssertSuccessful().AssertErrorOutputContains("Broadcasting pulse restart signal.")
	restart, found, err := cache.Get[int64](client.Context(), "laravel:pulse:restart")
	if err != nil || !found || restart != now.Unix() {
		t.Errorf("got %d %v %v", restart, found, err)
	}
}

func TestCheckStopsAfterARestart(t *testing.T) {
	client := newApp(t, servers(1))
	done := make(chan *laraveltest.CommandResult)
	go func() { done <- client.Command("pulse:check") }()
	time.Sleep(100 * time.Millisecond)
	client.Travel(time.Second)
	client.Command("pulse:restart").AssertSuccessful()
	select {
	case result := <-done:
		result.AssertSuccessful()
	case <-time.After(5 * time.Second):
		t.Fatal("pulse:check kept running after pulse:restart")
	}
}

func TestClearPurgesTypesOrEverything(t *testing.T) {
	client := newApp(t, nil)
	record(client, pulse.NewEntry("a", "x").Count())
	record(client, pulse.NewEntry("b", "x").Count())
	record(client, pulse.NewEntry("c", "x").Count())
	ingest(t, client)

	client.Command("pulse:clear --type=a --type=b").AssertSuccessful().AssertErrorOutputContains("[a, b]")
	if countRows(t, client, "pulse_entries", "") != 1 {
		t.Error("the types weren't purged")
	}
	client.Command("pulse:purge").AssertSuccessful()
	if countRows(t, client, "pulse_aggregates", "") != 0 {
		t.Error("pulse:purge left rows")
	}
}

func TestClearAsksInProduction(t *testing.T) {
	client := newApp(t, nil, laraveltest.Env(map[string]string{"APP_ENV": "production"}))
	record(client, pulse.NewEntry("a", "x").Count())
	ingest(t, client)

	client.Command("pulse:clear", laraveltest.Answer("Are you sure you want to run this command?", "no")).AssertFailed()
	if countRows(t, client, "pulse_entries", "") != 1 {
		t.Error("declining purged the data")
	}
	client.Command("pulse:clear --force").AssertSuccessful()
	if countRows(t, client, "pulse_entries", "") != 0 {
		t.Error("--force didn't purge")
	}
}

// fakeStream is an in-process Redis stream.
type fakeStream struct {
	mu       sync.Mutex
	messages []goredis.XMessage
	next     int
	trims    []string
}

func (s *fakeStream) XAdd(ctx context.Context, a *goredis.XAddArgs) *goredis.StringCmd {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next++
	id := fmt.Sprintf("%d-0", s.next)
	values := map[string]any{}
	for k, v := range a.Values.(map[string]any) {
		values[k] = fmt.Sprint(v)
	}
	s.messages = append(s.messages, goredis.XMessage{ID: id, Values: values})

	return goredis.NewStringResult(id, nil)
}

func (s *fakeStream) XRangeN(ctx context.Context, stream, start, stop string, count int64) *goredis.XMessageSliceCmd {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := min(int(count), len(s.messages))
	cmd := goredis.NewXMessageSliceCmd(ctx)
	cmd.SetVal(append([]goredis.XMessage(nil), s.messages[:n]...))

	return cmd
}

func (s *fakeStream) XDel(ctx context.Context, stream string, ids ...string) *goredis.IntCmd {
	s.mu.Lock()
	defer s.mu.Unlock()
	deleted := map[string]bool{}
	for _, id := range ids {
		deleted[id] = true
	}
	var kept []goredis.XMessage
	for _, m := range s.messages {
		if !deleted[m.ID] {
			kept = append(kept, m)
		}
	}
	s.messages = kept

	return goredis.NewIntResult(int64(len(ids)), nil)
}

func (s *fakeStream) XTrimMaxLenApprox(ctx context.Context, key string, maxLen, limit int64) *goredis.IntCmd {
	s.trims = append(s.trims, "MAXLEN "+strconv.FormatInt(maxLen, 10))

	return goredis.NewIntResult(0, nil)
}

func (s *fakeStream) XTrimMinIDApprox(ctx context.Context, key string, minID string, limit int64) *goredis.IntCmd {
	s.trims = append(s.trims, "MINID "+minID)

	return goredis.NewIntResult(0, nil)
}

func redisPackage(stream *fakeStream, keep string) *pulse.Package[User] {
	return pulse.New[User]().WithIngest(func(pulse.Storage) pulse.Ingest {
		return pulse.RedisIngest{Client: func(context.Context) pulse.Stream { return stream }, Keep: keep, Chunk: 2}
	})
}

func TestTheRedisIngestIsDigestedByWork(t *testing.T) {
	stream := &fakeStream{}
	client := newApp(t, redisPackage(stream, ""))
	ctx := client.Context()
	for i := range 5 {
		record(client, pulse.NewEntry("type", fmt.Sprint(i)).WithValue(int64(i)).Max().Count())
	}
	pulse.Set(ctx, pulse.NewValue("system", "web-1", "{}"))
	ingest(t, client)
	if len(stream.messages) != 6 || countRows(t, client, "pulse_entries", "") != 0 {
		t.Fatalf("got %d stream items and entries already stored", len(stream.messages))
	}

	client.Command("pulse:work --stop-when-empty").AssertSuccessful()
	if len(stream.messages) != 0 {
		t.Errorf("%d items are left on the stream", len(stream.messages))
	}
	if countRows(t, client, "pulse_entries", "type") != 5 || countRows(t, client, "pulse_values", "system") != 1 {
		t.Error("the stream's items weren't stored")
	}
	if rows := aggregates(t, client, "type", "max", 60); len(rows) != 5 {
		t.Errorf("the entries' aggregates weren't kept: %+v", rows)
	}
}

func TestTheRedisIngestTrimsByAgeOrLength(t *testing.T) {
	stream := &fakeStream{}
	client := newApp(t, redisPackage(stream, "2 hours"))
	if err := (pulse.RedisIngest{Client: func(context.Context) pulse.Stream { return stream }, Keep: "2 hours"}).Trim(client.Context()); err != nil {
		t.Fatal(err)
	}
	if err := (pulse.RedisIngest{Client: func(context.Context) pulse.Stream { return stream }, Keep: "500"}).Trim(client.Context()); err != nil {
		t.Fatal(err)
	}
	want := []string{"MINID " + strconv.FormatInt(now.Add(-2*time.Hour).UnixMilli(), 10), "MAXLEN 500"}
	if fmt.Sprint(stream.trims) != fmt.Sprint(want) {
		t.Errorf("got %v, want %v", stream.trims, want)
	}
}

func TestTheNullIngestDropsEverything(t *testing.T) {
	// PULSE_INGEST_DRIVER=null reads as unset, as PHP's env() reads it, so
	// the null ingest is chosen in code.
	client := newApp(t, pulse.New[User](func(cfg *pulse.Config) { cfg.Ingest.Driver = "null" }))
	record(client, pulse.NewEntry("type", "a").Count())
	ingest(t, client)
	if countRows(t, client, "pulse_entries", "") != 0 {
		t.Error("the null ingest stored entries")
	}
}
