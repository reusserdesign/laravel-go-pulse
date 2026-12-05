package pulse_test

import (
	"fmt"
	"testing"
	"time"

	"go.laravel.com/db"
	"go.laravel.com/laraveltest"

	pulse "github.com/reusserdesign/laravel-go-pulse"
)

func at(clock string) time.Time {
	t, err := time.Parse(time.DateTime, clock)
	if err != nil {
		panic(err)
	}

	return t
}

func record(client *laraveltest.Client, e pulse.Entry) {
	pulse.Record(client.Context(), e)
}

func all(e pulse.Entry) pulse.Entry {
	return e.Count().Min().Max().Sum().Avg()
}

func TestStoringAggregatesEachPeriod(t *testing.T) {
	client := newApp(t, nil)
	record(client, all(pulse.NewEntry("type", "key1").WithValue(200)))
	record(client, all(pulse.NewEntry("type", "key1").WithValue(100)))
	record(client, all(pulse.NewEntry("type", "key2").WithValue(400)))
	if n := ingest(t, client); n != 3 {
		t.Fatalf("ingested %d items, want 3", n)
	}

	if got := countRows(t, client, "pulse_entries", "type"); got != 3 {
		t.Fatalf("got %d entries, want 3", got)
	}
	if got := countRows(t, client, "pulse_aggregates", ""); got != 40 {
		t.Fatalf("got %d aggregates, want 40: 2 keys, 5 aggregates, 4 periods", got)
	}
	want := map[string][2]float64{"avg": {150, 400}, "count": {2, 1}, "max": {200, 400}, "min": {100, 400}, "sum": {300, 400}}
	for _, period := range []int64{60, 360, 1440, 10080} {
		for aggregate, values := range want {
			rows := aggregates(t, client, "type", aggregate, period)
			if len(rows) != 2 || rows[0].Value != values[0] || rows[1].Value != values[1] {
				t.Errorf("%s over %d: got %+v, want %v", aggregate, period, rows, values)
			}
		}
	}

	record(client, all(pulse.NewEntry("type", "key1").WithValue(600)))
	ingest(t, client)

	want = map[string][2]float64{"avg": {300, 400}, "count": {3, 1}, "max": {600, 400}, "min": {100, 400}, "sum": {900, 400}}
	for _, period := range []int64{60, 360, 1440, 10080} {
		for aggregate, values := range want {
			rows := aggregates(t, client, "type", aggregate, period)
			if len(rows) != 2 || rows[0].Value != values[0] || rows[1].Value != values[1] {
				t.Errorf("after an upsert, %s over %d: got %+v, want %v", aggregate, period, rows, values)
			}
		}
	}
	if rows := aggregates(t, client, "type", "avg", 60); rows[0].Count == nil || *rows[0].Count != 3 {
		t.Errorf("the average's count is %v, want 3", rows[0].Count)
	}
}

func TestEntriesOnlyInBucketsAreNotEntries(t *testing.T) {
	client := newApp(t, nil)
	record(client, pulse.NewEntry("cpu", "web-1").WithValue(50).Avg().OnlyBuckets())
	ingest(t, client)

	if got := countRows(t, client, "pulse_entries", ""); got != 0 {
		t.Errorf("got %d entries, want none", got)
	}
	if got := countRows(t, client, "pulse_aggregates", "cpu"); got != 4 {
		t.Errorf("got %d aggregates, want one each period", got)
	}
}

func TestEntriesThatWouldBeTrimmedAreNotAggregated(t *testing.T) {
	client := newApp(t, nil)
	record(client, pulse.NewEntry("type", "old").At(now.Add(-2*time.Hour)).Count())
	ingest(t, client)

	for period, want := range map[int64]int{60: 0, 360: 1, 1440: 1, 10080: 1} {
		if got := len(aggregates(t, client, "type", "count", period)); got != want {
			t.Errorf("period %d has %d buckets, want %d", period, got, want)
		}
	}
}

func TestValuesCollapseToTheLatest(t *testing.T) {
	client := newApp(t, nil)
	ctx := client.Context()
	pulse.Set(ctx, pulse.NewValue("system", "web-1", "first"))
	pulse.Set(ctx, pulse.NewValue("system", "web-1", "second"))
	pulse.Set(ctx, pulse.NewValue("system", "web-2", "other"))
	ingest(t, client)

	values, err := pulse.From(ctx).Values(ctx, "system")
	if err != nil {
		t.Fatal(err)
	}
	if len(values) != 2 || values["web-1"].Value != "second" || values["web-2"].Value != "other" {
		t.Fatalf("got %+v", values)
	}
	if values["web-1"].Timestamp != now.Unix() {
		t.Errorf("timestamp %d, want %d", values["web-1"].Timestamp, now.Unix())
	}

	client.Travel(time.Minute)
	pulse.Set(ctx, pulse.NewValue("system", "web-1", "third"))
	ingest(t, client)
	values, err = pulse.From(ctx).Values(ctx, "system", "web-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(values) != 1 || values["web-1"].Value != "third" || values["web-1"].Timestamp != now.Add(time.Minute).Unix() {
		t.Errorf("after an upsert, got %+v", values)
	}
}

// recordWindow records slow requests outside the window, in its tail, and in
// its current buckets, as PHP's storage tests do.
func recordWindow(t *testing.T, client *laraveltest.Client) {
	t.Helper()
	client.TravelTo(at("2000-01-01 12:00:00"))
	record(client, all(pulse.NewEntry("slow_request", "GET /foo").WithValue(100)))
	record(client, all(pulse.NewEntry("slow_request", "GET /bar").WithValue(200)))

	client.TravelTo(at("2000-01-01 12:00:01"))
	for _, v := range []int64{100, 200, 300, 400} {
		record(client, all(pulse.NewEntry("slow_request", "GET /foo").WithValue(v)))
	}
	for _, v := range []int64{200, 400, 600} {
		record(client, all(pulse.NewEntry("slow_request", "GET /bar").WithValue(v)))
	}

	client.TravelTo(at("2000-01-01 12:59:00"))
	for _, v := range []int64{100, 200, 300, 400} {
		record(client, all(pulse.NewEntry("slow_request", "GET /foo").WithValue(v)))
	}
	for _, v := range []int64{200, 400, 600} {
		record(client, all(pulse.NewEntry("slow_request", "GET /bar").WithValue(v)))
	}
	ingest(t, client)
	client.TravelTo(at("2000-01-01 13:00:00"))
}

func TestAggregatingOneType(t *testing.T) {
	client := newApp(t, nil)
	recordWindow(t, client)
	ctx := client.Context()
	p := pulse.From(ctx)

	rows, err := p.Aggregate(ctx, "slow_request", []pulse.Aggregate{pulse.Count}, time.Hour, pulse.Order{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].Key != "GET /foo" || value(rows[0].Count) != 8 || rows[1].Key != "GET /bar" || value(rows[1].Count) != 6 {
		t.Fatalf("got %s", describeRows(rows))
	}

	rows, err = p.Aggregate(ctx, "slow_request", []pulse.Aggregate{pulse.Min, pulse.Max, pulse.Sum, pulse.Avg, pulse.Count}, time.Hour, pulse.Order{})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"GET /bar min=200 max=600 sum=2400 avg=400 count=6", "GET /foo min=100 max=400 sum=2000 avg=250 count=8"}
	if got := describeRows(rows); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	rows, err = p.Aggregate(ctx, "slow_request", []pulse.Aggregate{pulse.Max, pulse.Count}, time.Hour, pulse.Order{By: "count", Ascending: true, Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Key != "GET /bar" {
		t.Errorf("ordered by count ascending, got %v", describeRows(rows))
	}
}

func describeRows(rows []pulse.AggregateRow) []string {
	var out []string
	for _, row := range rows {
		text := row.Key
		for _, a := range []pulse.Aggregate{pulse.Min, pulse.Max, pulse.Sum, pulse.Avg, pulse.Count} {
			if v := row.Get(a); v != nil {
				text += fmt.Sprintf(" %s=%g", a, *v)
			}
		}
		out = append(out, text)
	}

	return out
}

func TestAggregatingRejectsUnknownAggregates(t *testing.T) {
	client := newApp(t, nil)
	ctx := client.Context()
	if _, err := pulse.From(ctx).Aggregate(ctx, "slow_request", []pulse.Aggregate{"median"}, time.Hour, pulse.Order{}); err == nil {
		t.Error("an unknown aggregate was accepted")
	}
	if _, err := pulse.From(ctx).Graph(ctx, []string{"cpu"}, "median", time.Hour); err == nil {
		t.Error("an unknown aggregate was accepted by Graph")
	}
	if _, err := pulse.From(ctx).Aggregate(ctx, "slow_request", []pulse.Aggregate{pulse.Max}, time.Hour, pulse.Order{By: "count"}); err == nil {
		t.Error("ordering by an aggregate that isn't asked for was accepted")
	}
}

// recordCacheWindow records cache hits and misses outside the window, in its
// tail, and in its current buckets.
func recordCacheWindow(t *testing.T, client *laraveltest.Client) {
	t.Helper()
	times := func(typ, key string, n int) {
		for range n {
			record(client, pulse.NewEntry(typ, key).Count())
		}
	}
	client.TravelTo(at("2000-01-01 12:00:00"))
	times("cache_hit", "flight:*", 1)
	times("cache_hit", "user:*", 1)
	times("cache_miss", "flight:*", 1)
	times("cache_miss", "user:*", 1)
	for _, clock := range []string{"2000-01-01 12:00:01", "2000-01-01 12:59:59"} {
		client.TravelTo(at(clock))
		times("cache_hit", "flight:*", 4)
		times("cache_miss", "flight:*", 3)
		times("cache_hit", "user:*", 2)
		times("cache_miss", "user:*", 1)
	}
	ingest(t, client)
	client.TravelTo(at("2000-01-01 13:00:00"))
}

func TestAggregatingTypesPerKey(t *testing.T) {
	client := newApp(t, nil)
	recordCacheWindow(t, client)
	ctx := client.Context()

	rows, err := pulse.From(ctx).AggregateTypes(ctx, []string{"cache_hit", "cache_miss"}, pulse.Count, time.Hour, pulse.Order{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("got %d rows", len(rows))
	}
	got := fmt.Sprintf("%s %g %g, %s %g %g", rows[0].Key, value(rows[0].Types["cache_hit"]), value(rows[0].Types["cache_miss"]),
		rows[1].Key, value(rows[1].Types["cache_hit"]), value(rows[1].Types["cache_miss"]))
	if want := "flight:* 8 6, user:* 4 2"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestAggregatingTotals(t *testing.T) {
	client := newApp(t, nil)
	recordCacheWindow(t, client)
	ctx := client.Context()

	totals, err := pulse.From(ctx).AggregateTotal(ctx, []string{"cache_hit", "cache_miss"}, pulse.Count, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if totals["cache_hit"] != 12 || totals["cache_miss"] != 8 {
		t.Errorf("got %v, want 12 hits and 8 misses", totals)
	}
}

func TestGraphingPadsSixtyPoints(t *testing.T) {
	client := newApp(t, nil)
	ctx := client.Context()
	record(client, pulse.NewEntry("cpu", "web-1").WithValue(40).At(now.Add(-2*time.Minute)).Avg().OnlyBuckets())
	record(client, pulse.NewEntry("cpu", "web-1").WithValue(60).At(now.Add(-2*time.Minute)).Avg().OnlyBuckets())
	record(client, pulse.NewEntry("memory", "web-2").WithValue(1024).At(now).Avg().OnlyBuckets())
	ingest(t, client)

	graph, err := pulse.From(ctx).Graph(ctx, []string{"cpu", "memory"}, pulse.Avg, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if len(graph) != 2 {
		t.Fatalf("got keys %v", graph)
	}
	cpu := graph["web-1"]["cpu"]
	if len(cpu) != 60 || len(graph["web-1"]["memory"]) != 60 {
		t.Fatalf("got %d and %d points", len(cpu), len(graph["web-1"]["memory"]))
	}
	if cpu[59].Value != nil || cpu[57].Value == nil || *cpu[57].Value != 50 {
		t.Errorf("points are %v %v %v", cpu[57].Value, cpu[58].Value, cpu[59].Value)
	}
	if !cpu[59].Bucket.Equal(now) || !cpu[0].Bucket.Equal(now.Add(-59*time.Minute)) {
		t.Errorf("buckets run from %v to %v", cpu[0].Bucket, cpu[59].Bucket)
	}
	if v := graph["web-2"]["memory"][59].Value; v == nil || *v != 1024 {
		t.Errorf("memory is %v", v)
	}
}

func TestTrimmingDeletesOldData(t *testing.T) {
	client := newApp(t, nil, laraveltest.Env(map[string]string{"PULSE_STORAGE_KEEP": "2 hours"}))
	ctx := client.Context()
	record(client, pulse.NewEntry("type", "old").At(now.Add(-3*time.Hour)).Count())
	pulse.Set(ctx, pulse.NewValue("system", "old", "{}").At(now.Add(-3*time.Hour)))
	record(client, pulse.NewEntry("type", "new").Count())
	ingest(t, client)

	if err := pulse.From(ctx).Trim(ctx); err != nil {
		t.Fatal(err)
	}
	if got := countRows(t, client, "pulse_entries", ""); got != 1 {
		t.Errorf("got %d entries, want the new one", got)
	}
	if got := countRows(t, client, "pulse_values", ""); got != 0 {
		t.Errorf("got %d values, want none", got)
	}
	old, err := db.Table("pulse_aggregates").Where("key", "=", "old").Count(ctx)
	if err != nil || old != 0 {
		t.Errorf("got %d of the old entry's buckets (%v), want none", old, err)
	}
	if got := len(aggregates(t, client, "type", "count", 60)); got != 1 {
		t.Errorf("got %d buckets of the hour, want the new entry's", got)
	}
}

func TestPurgingTypes(t *testing.T) {
	client := newApp(t, nil)
	ctx := client.Context()
	record(client, pulse.NewEntry("keep", "a").Count())
	record(client, pulse.NewEntry("drop", "b").Count())
	pulse.Set(ctx, pulse.NewValue("drop", "c", "x"))
	ingest(t, client)

	if err := pulse.From(ctx).Purge(ctx, "drop"); err != nil {
		t.Fatal(err)
	}
	if countRows(t, client, "pulse_entries", "drop") != 0 || countRows(t, client, "pulse_aggregates", "drop") != 0 || countRows(t, client, "pulse_values", "drop") != 0 {
		t.Error("the purged type's rows remain")
	}
	if countRows(t, client, "pulse_entries", "keep") != 1 {
		t.Error("another type's rows were purged")
	}
	if err := pulse.From(ctx).Purge(ctx); err != nil {
		t.Fatal(err)
	}
	if countRows(t, client, "pulse_aggregates", "") != 0 {
		t.Error("purging everything left rows")
	}
}

func TestKeyHashesAreMD5OfTheKey(t *testing.T) {
	client := newApp(t, nil)
	record(client, pulse.NewEntry("type", "key").Count())
	ingest(t, client)

	var hash string
	if err := db.From(client.Context()).QueryRowContext(client.Context(), "select key_hash from pulse_entries").Scan(&hash); err != nil {
		t.Fatal(err)
	}
	// md5("key"), as text on SQLite, a UUID on PostgreSQL, binary on MySQL.
	for _, want := range []string{"3c6e0b8a9c15224a8228b9a98ca1531d", "3c6e0b8a-9c15-224a-8228-b9a98ca1531d", "\x3c\x6e\x0b\x8a\x9c\x15\x22\x4a\x82\x28\xb9\xa9\x8c\xa1\x53\x1d"} {
		if hash == want {
			return
		}
	}
	t.Errorf("key_hash is %q", hash)
}
