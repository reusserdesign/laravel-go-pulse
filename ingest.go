package pulse

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

// Ingest takes recorded items from each process to storage, as PHP's
// Laravel\Pulse\Contracts\Ingest does: [StorageIngest] writes them straight
// to storage, [RedisIngest] adds them to a Redis stream that pulse:work
// digests, and [NullIngest] drops them.
type Ingest interface {
	// Ingest takes items in.
	Ingest(ctx context.Context, items []Item) error
	// Trim deletes old data from what Ingest writes to.
	Trim(ctx context.Context) error
	// Digest moves ingested items to storage, returning how many it moved.
	Digest(ctx context.Context, storage Storage) (int, error)
}

// StorageIngest writes items straight to storage.
type StorageIngest struct {
	Storage Storage
}

// Ingest stores items.
func (i StorageIngest) Ingest(ctx context.Context, items []Item) error {
	return i.Storage.Store(ctx, items)
}

// Trim trims storage.
func (i StorageIngest) Trim(ctx context.Context) error {
	return i.Storage.Trim(ctx)
}

// Digest does nothing: items are already stored.
func (StorageIngest) Digest(context.Context, Storage) (int, error) {
	return 0, nil
}

// NullIngest drops items.
type NullIngest struct{}

// Ingest drops items.
func (NullIngest) Ingest(context.Context, []Item) error { return nil }

// Trim does nothing.
func (NullIngest) Trim(context.Context) error { return nil }

// Digest does nothing.
func (NullIngest) Digest(context.Context, Storage) (int, error) { return 0, nil }

// Stream is the part of a Redis client that [RedisIngest] uses. The
// application's redis.Client is one.
type Stream interface {
	XAdd(ctx context.Context, a *goredis.XAddArgs) *goredis.StringCmd
	XRangeN(ctx context.Context, stream, start, stop string, count int64) *goredis.XMessageSliceCmd
	XDel(ctx context.Context, stream string, ids ...string) *goredis.IntCmd
	XTrimMaxLenApprox(ctx context.Context, key string, maxLen, limit int64) *goredis.IntCmd
	XTrimMinIDApprox(ctx context.Context, key string, minID string, limit int64) *goredis.IntCmd
}

// IngestStream is the Redis stream that requests add to and pulse:work
// reads, as in PHP.
const IngestStream = "laravel:pulse:ingest"

// RedisIngest adds items to the laravel:pulse:ingest stream, so requests
// don't wait on the database; pulse:work moves them to storage.
//
// Items are JSON in place of PHP's serialize(), so PHP and Go workers don't
// share a stream.
type RedisIngest struct {
	// Client returns the Redis connection of the stream.
	Client func(ctx context.Context) Stream
	// Keep is how long the stream keeps items, such as "7 days", or how many
	// items as a whole number.
	Keep string
	// Chunk is how many items Digest stores at once.
	Chunk int
}

// streamItem is an item on the stream.
type streamItem struct {
	Kind         string      `json:"kind"`
	Timestamp    int64       `json:"timestamp"`
	Type         string      `json:"type"`
	Key          string      `json:"key"`
	Value        *int64      `json:"value,omitempty"`
	Text         string      `json:"text,omitempty"`
	Aggregations []Aggregate `json:"aggregations,omitempty"`
	OnlyBuckets  bool        `json:"only_buckets,omitempty"`
}

func encodeItem(item Item) ([]byte, error) {
	switch item := item.(type) {
	case Entry:
		return json.Marshal(streamItem{Kind: "entry", Timestamp: item.Timestamp, Type: item.Type, Key: item.Key, Value: item.Value, Aggregations: item.aggregations, OnlyBuckets: item.onlyBuckets})
	case Value:
		return json.Marshal(streamItem{Kind: "value", Timestamp: item.Timestamp, Type: item.Type, Key: item.Key, Text: item.Value})
	}

	return nil, fmt.Errorf("pulse: can't ingest a %T", item)
}

func decodeItem(data string) (Item, error) {
	var s streamItem
	if err := json.Unmarshal([]byte(data), &s); err != nil {
		return nil, err
	}
	switch s.Kind {
	case "entry":
		for _, aggregate := range s.Aggregations {
			if err := aggregate.valid(); err != nil {
				return nil, err
			}
		}

		return Entry{Timestamp: s.Timestamp, Type: s.Type, Key: s.Key, Value: s.Value, aggregations: s.Aggregations, onlyBuckets: s.OnlyBuckets}, nil
	case "value":
		return Value{Timestamp: s.Timestamp, Type: s.Type, Key: s.Key, Value: s.Text}, nil
	}

	return nil, fmt.Errorf("pulse: the stream item kind %q isn't an entry or a value", s.Kind)
}

// Ingest adds each item to the stream, in a pipeline when the client has
// one.
func (i RedisIngest) Ingest(ctx context.Context, items []Item) error {
	if len(items) == 0 {
		return nil
	}
	payloads := make([]string, 0, len(items))
	for _, item := range items {
		data, err := encodeItem(item)
		if err != nil {
			return err
		}
		payloads = append(payloads, string(data))
	}
	client := i.Client(ctx)
	if pipelined, ok := client.(interface {
		Pipelined(ctx context.Context, fn func(goredis.Pipeliner) error) ([]goredis.Cmder, error)
	}); ok {
		_, err := pipelined.Pipelined(ctx, func(pipe goredis.Pipeliner) error {
			for _, payload := range payloads {
				pipe.XAdd(ctx, &goredis.XAddArgs{Stream: IngestStream, Values: map[string]any{"data": payload}})
			}

			return nil
		})

		return err
	}
	for _, payload := range payloads {
		if err := client.XAdd(ctx, &goredis.XAddArgs{Stream: IngestStream, Values: map[string]any{"data": payload}}).Err(); err != nil {
			return err
		}
	}

	return nil
}

// Trim deletes items older than Keep, or beyond Keep items.
func (i RedisIngest) Trim(ctx context.Context) error {
	keep := strings.TrimSpace(i.Keep)
	if keep == "" {
		keep = "7 days"
	}
	client := i.Client(ctx)
	if n, err := strconv.ParseInt(keep, 10, 64); err == nil {
		return client.XTrimMaxLenApprox(ctx, IngestStream, n, 0).Err()
	}
	interval, err := parseInterval(keep)
	if err != nil {
		return fmt.Errorf("pulse: PULSE_INGEST_KEEP is set to %q, which %w", keep, err)
	}
	minID := strconv.FormatInt(clock(ctx).Add(-interval).UnixMilli(), 10)

	return client.XTrimMinIDApprox(ctx, IngestStream, minID, 0).Err()
}

// Digest stores the stream's items a chunk at a time, deleting each chunk
// once it's stored.
func (i RedisIngest) Digest(ctx context.Context, storage Storage) (int, error) {
	chunk := int64(i.Chunk)
	if chunk <= 0 {
		chunk = 1000
	}
	client := i.Client(ctx)
	total := 0
	for {
		messages, err := client.XRangeN(ctx, IngestStream, "-", "+", chunk).Result()
		if err != nil {
			return total, err
		}
		if len(messages) == 0 {
			return total, nil
		}
		ids := make([]string, 0, len(messages))
		items := make([]Item, 0, len(messages))
		for _, message := range messages {
			ids = append(ids, message.ID)
			data, _ := message.Values["data"].(string)
			item, err := decodeItem(data)
			if err != nil {
				// An item that can't be read can never be stored, so it's
				// dropped rather than blocking the stream.
				continue
			}
			items = append(items, item)
		}
		if err := storage.Store(ctx, items); err != nil {
			return total, err
		}
		if err := client.XDel(ctx, IngestStream, ids...).Err(); err != nil {
			return total, err
		}
		total += len(messages)
		if int64(len(messages)) < chunk {
			return total, nil
		}
	}
}

var (
	_ Ingest = StorageIngest{}
	_ Ingest = NullIngest{}
	_ Ingest = RedisIngest{}
)

// sleep waits d or until ctx is done, reporting whether it waited.
func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
