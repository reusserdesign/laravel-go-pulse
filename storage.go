package pulse

import (
	"cmp"
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/db"
)

// Storage keeps what Pulse records and answers the dashboard's queries, as
// PHP's Laravel\Pulse\Contracts\Storage does. [DatabaseStorage] is the only
// one built in.
type Storage interface {
	// Store writes items: entries to pulse_entries and their aggregates to
	// pulse_aggregates, and values to pulse_values.
	Store(ctx context.Context, items []Item) error
	// Trim deletes data older than it's kept for.
	Trim(ctx context.Context) error
	// Purge deletes the data of types, or all data when there are none.
	Purge(ctx context.Context, types ...string) error
	// Values returns the values of typ by key, only of keys when any are
	// given.
	Values(ctx context.Context, typ string, keys ...string) (map[string]StoredValue, error)
	// Graph returns 60 points of each type's aggregate over interval, by
	// key.
	Graph(ctx context.Context, types []string, aggregate Aggregate, interval time.Duration) (Graph, error)
	// Aggregate returns the aggregates of typ's keys over interval.
	Aggregate(ctx context.Context, typ string, aggregates []Aggregate, interval time.Duration, order Order) ([]AggregateRow, error)
	// AggregateTypes returns aggregate of each type for each key over
	// interval.
	AggregateTypes(ctx context.Context, types []string, aggregate Aggregate, interval time.Duration, order Order) ([]TypesRow, error)
	// AggregateTotal returns aggregate of all of each type's keys over
	// interval, by type.
	AggregateTotal(ctx context.Context, types []string, aggregate Aggregate, interval time.Duration) (map[string]float64, error)
}

// StoredValue is a row of pulse_values.
type StoredValue struct {
	Timestamp int64
	Key       string
	Value     string
}

// Graph is readings by key, then by type: 60 points each, oldest first.
type Graph map[string]map[string][]GraphPoint

// GraphPoint is one bucket of a [Graph]. Value is nil when nothing was
// recorded in it.
type GraphPoint struct {
	Bucket time.Time
	Value  *float64
}

// AggregateRow is a key and the aggregates asked of it. Aggregates not asked
// for, or without data, are nil.
type AggregateRow struct {
	Key                       string
	Count, Min, Max, Sum, Avg *float64
}

// Get returns the row's aggregate, or nil.
func (r AggregateRow) Get(aggregate Aggregate) *float64 {
	switch aggregate {
	case Count:
		return r.Count
	case Min:
		return r.Min
	case Max:
		return r.Max
	case Sum:
		return r.Sum
	case Avg:
		return r.Avg
	}

	return nil
}

// TypesRow is a key and its aggregate of each type, by type.
type TypesRow struct {
	Key   string
	Types map[string]*float64
}

// Order sorts and limits [Storage.Aggregate] and [Storage.AggregateTypes].
// The zero Order sorts by the first aggregate or type, descending, and
// returns up to 101 rows, as PHP does.
type Order struct {
	// By is the aggregate, or the type, to sort by.
	By string
	// Ascending sorts smallest first.
	Ascending bool
	// Limit is how many rows to return.
	Limit int
}

// periods are the bucket sizes of pulse_aggregates, in minutes: an hour, six
// hours, a day and a week. A period of p minutes keeps buckets p seconds
// wide, so each period's graph has 60 of them.
var periods = []int64{60, 360, 1440, 10080}

// DatabaseStorage keeps Pulse's data in its three tables, on the connection
// that PULSE_DB_CONNECTION names.
type DatabaseStorage struct {
	// Connection is the database connection, or "" for the default one.
	Connection string
	// Chunk is how many rows each insert writes.
	Chunk int
	// Keep is how long data is kept, at most seven days.
	Keep time.Duration
}

// NewDatabaseStorage returns the storage that cfg describes.
func NewDatabaseStorage(cfg StorageConfig) *DatabaseStorage {
	return &DatabaseStorage{Connection: cfg.Connection, Chunk: cfg.Chunk, Keep: cfg.Keep}
}

// on returns ctx on Pulse's connection, marked so the slow queries recorder
// leaves its queries out.
func (s *DatabaseStorage) on(ctx context.Context) context.Context {
	ctx = Ignore(ctx)
	if s.Connection != "" {
		ctx = db.Connection(ctx, s.Connection)
	}

	return ctx
}

func (s *DatabaseStorage) chunk() int {
	if s.Chunk <= 0 {
		return 1000
	}

	return s.Chunk
}

// sqlDialect quotes and upserts for one database.
type sqlDialect struct {
	db.Dialect
}

func (d sqlDialect) q(identifier string) string {
	return d.Quote(identifier)
}

func (d sqlDialect) mysql() bool {
	return d.Dialect == db.MySQL || d.Dialect == db.MariaDB
}

// manualKeyHash reports whether Pulse fills key_hash itself: on SQLite,
// where it isn't a generated column.
func (d sqlDialect) manualKeyHash() bool {
	return d.Dialect == db.SQLite
}

// bind numbers ? placeholders $1, $2 and so on for PostgreSQL. Pulse's
// queries have no question marks inside quotes.
func (d sqlDialect) bind(query string) string {
	if d.Dialect != db.Postgres {
		return query
	}
	var b strings.Builder
	n := 0
	for _, c := range query {
		if c == '?' {
			n++
			b.WriteString("$" + strconv.Itoa(n))

			continue
		}
		b.WriteRune(c)
	}

	return b.String()
}

func keyHash(key string) string {
	sum := md5.Sum([]byte(key))

	return hex.EncodeToString(sum[:])
}

// Store writes items in one transaction, tried up to three times, as PHP
// does.
func (s *DatabaseStorage) Store(ctx context.Context, items []Item) error {
	if len(items) == 0 {
		return nil
	}
	ctx = s.on(ctx)
	d := sqlDialect{db.From(ctx).Dialect()}
	now := clock(ctx).Unix()

	var entries []Entry
	var values []Value
	for _, item := range items {
		switch item := item.(type) {
		case Entry:
			entries = append(entries, item)
		case *Entry:
			entries = append(entries, *item)
		case Value:
			values = append(values, item)
		case *Value:
			values = append(values, *item)
		}
	}

	var statements []statement
	var rows [][]any
	for _, entry := range entries {
		if entry.onlyBuckets {
			continue
		}
		var value any
		if entry.Value != nil {
			value = *entry.Value
		}
		row := []any{entry.Timestamp, entry.Type, entry.Key}
		if d.manualKeyHash() {
			row = append(row, keyHash(entry.Key))
		}
		rows = append(rows, append(row, value))
	}
	entryColumns := []string{"timestamp", "type", "key"}
	if d.manualKeyHash() {
		entryColumns = append(entryColumns, "key_hash")
	}
	entryColumns = append(entryColumns, "value")
	statements = append(statements, d.inserts("pulse_entries", entryColumns, rows, "", s.chunk())...)

	for _, aggregate := range []Aggregate{Count, Min, Max, Sum, Avg} {
		aggregates := preaggregate(entries, aggregate, now)
		columns := []string{"bucket", "period", "type", "aggregate", "key"}
		if d.manualKeyHash() {
			columns = append(columns, "key_hash")
		}
		columns = append(columns, "value")
		if aggregate == Avg {
			columns = append(columns, "count")
		}
		rows := make([][]any, 0, len(aggregates))
		for _, a := range aggregates {
			row := []any{a.bucket, a.period, a.typ, string(aggregate), a.key}
			if d.manualKeyHash() {
				row = append(row, keyHash(a.key))
			}
			row = append(row, a.value)
			if aggregate == Avg {
				row = append(row, a.count)
			}
			rows = append(rows, row)
		}
		statements = append(statements, d.inserts("pulse_aggregates", columns, rows, d.upsertAggregate(aggregate), s.chunk())...)
	}

	values = collapseValues(values)
	valueColumns := []string{"timestamp", "type", "key"}
	if d.manualKeyHash() {
		valueColumns = append(valueColumns, "key_hash")
	}
	valueColumns = append(valueColumns, "value")
	rows = rows[:0]
	for _, value := range values {
		row := []any{value.Timestamp, value.Type, value.Key}
		if d.manualKeyHash() {
			row = append(row, keyHash(value.Key))
		}
		rows = append(rows, append(row, value.Value))
	}
	statements = append(statements, d.inserts("pulse_values", valueColumns, rows, d.upsertValues(), s.chunk())...)

	if len(statements) == 0 {
		return nil
	}

	return db.TransactionWithAttempts(ctx, 3, func(ctx context.Context) error {
		conn := db.From(ctx)
		for _, st := range statements {
			if _, err := conn.ExecContext(ctx, d.bind(st.sql), st.args...); err != nil {
				return err
			}
		}

		return nil
	})
}

type statement struct {
	sql  string
	args []any
}

// inserts returns insert statements of rows into table, chunk rows each,
// each ending with suffix.
func (d sqlDialect) inserts(table string, columns []string, rows [][]any, suffix string, chunk int) []statement {
	if len(rows) == 0 {
		return nil
	}
	quoted := make([]string, len(columns))
	for i, column := range columns {
		quoted[i] = d.q(column)
	}
	placeholders := "(" + strings.TrimSuffix(strings.Repeat("?, ", len(columns)), ", ") + ")"

	var statements []statement
	for batch := range slices.Chunk(rows, chunk) {
		var b strings.Builder
		b.WriteString("insert into " + d.q(table) + " (" + strings.Join(quoted, ", ") + ") values ")
		args := make([]any, 0, len(batch)*len(columns))
		for i, row := range batch {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(placeholders)
			args = append(args, row...)
		}
		if suffix != "" {
			b.WriteString(" " + suffix)
		}
		statements = append(statements, statement{sql: b.String(), args: args})
	}

	return statements
}

// upsertAggregate returns the clause that merges a bucket's new aggregate
// into its stored one.
func (d sqlDialect) upsertAggregate(aggregate Aggregate) string {
	if d.mysql() {
		value, count := "`value`", "`count`"
		var set string
		switch aggregate {
		case Count, Sum:
			set = value + " = " + value + " + values(" + value + ")"
		case Min:
			set = value + " = least(" + value + ", values(" + value + "))"
		case Max:
			set = value + " = greatest(" + value + ", values(" + value + "))"
		case Avg:
			set = value + " = (" + value + " * " + count + " + (values(" + value + ") * values(" + count + "))) / (" + count + " + values(" + count + ")), " +
				count + " = " + count + " + values(" + count + ")"
		}

		return "on duplicate key update " + set
	}

	stored, stCount := d.q("pulse_aggregates.value"), d.q("pulse_aggregates.count")
	excluded, exCount := `"excluded"."value"`, `"excluded"."count"`
	least, greatest := "least", "greatest"
	if d.Dialect == db.SQLite {
		least, greatest = "min", "max"
	}
	var set string
	switch aggregate {
	case Count, Sum:
		set = d.q("value") + " = " + stored + " + " + excluded
	case Min:
		set = d.q("value") + " = " + least + "(" + stored + ", " + excluded + ")"
	case Max:
		set = d.q("value") + " = " + greatest + "(" + stored + ", " + excluded + ")"
	case Avg:
		set = d.q("value") + " = (" + stored + " * " + stCount + " + (" + excluded + " * " + exCount + ")) / (" + stCount + " + " + exCount + "), " +
			d.q("count") + " = " + stCount + " + " + exCount
	}

	return "on conflict (" + d.q("bucket") + ", " + d.q("period") + ", " + d.q("type") + ", " + d.q("aggregate") + ", " + d.q("key_hash") + ") do update set " + set
}

// upsertValues returns the clause that replaces a stored value.
func (d sqlDialect) upsertValues() string {
	if d.mysql() {
		return "on duplicate key update `timestamp` = values(`timestamp`), `value` = values(`value`)"
	}

	return "on conflict (" + d.q("type") + ", " + d.q("key_hash") + ") do update set " +
		d.q("timestamp") + ` = "excluded"."timestamp", ` + d.q("value") + ` = "excluded"."value"`
}

// bucketAggregate is one row of pulse_aggregates before it's upserted.
type bucketAggregate struct {
	bucket, period int64
	typ, key       string
	value          float64
	count          int64
}

// preaggregate combines entries kept in aggregate into one row for each
// bucket of each period, leaving out buckets that trimming would delete.
func preaggregate(entries []Entry, aggregate Aggregate, now int64) []bucketAggregate {
	var order []string
	aggregates := map[string]*bucketAggregate{}
	for _, entry := range entries {
		if !entry.has(aggregate) {
			continue
		}
		for _, period := range periods {
			if entry.Timestamp < now-period*60 {
				continue
			}
			bucket := int64(math.Floor(float64(entry.Timestamp)/float64(period))) * period
			id := fmt.Sprintf("%s:%d:%d:%s", entry.Type, period, bucket, entry.Key)
			value := float64(entry.value())
			a, ok := aggregates[id]
			if !ok {
				a = &bucketAggregate{bucket: bucket, period: period, typ: entry.Type, key: entry.Key}
				aggregates[id] = a
				order = append(order, id)
				switch aggregate {
				case Count:
					a.value = 1
				default:
					a.value = value
				}
				a.count = 1

				continue
			}
			switch aggregate {
			case Count:
				a.value++
			case Min:
				a.value = math.Min(a.value, value)
			case Max:
				a.value = math.Max(a.value, value)
			case Sum:
				a.value += value
			case Avg:
				a.value = (a.value*float64(a.count) + value) / float64(a.count+1)
			}
			a.count++
		}
	}

	result := make([]bucketAggregate, len(order))
	for i, id := range order {
		result[i] = *aggregates[id]
	}

	return result
}

// collapseValues keeps the last value of each type and key.
func collapseValues(values []Value) []Value {
	seen := map[[2]string]bool{}
	var kept []Value
	for _, value := range slices.Backward(values) {
		id := [2]string{value.Type, value.Key}
		if seen[id] {
			continue
		}
		seen[id] = true
		kept = append(kept, value)
	}
	slices.Reverse(kept)

	return kept
}

// Trim deletes values and entries older than Keep, or seven days, and each
// period's buckets that have left its window.
func (s *DatabaseStorage) Trim(ctx context.Context) error {
	ctx = s.on(ctx)
	conn := db.From(ctx)
	d := sqlDialect{conn.Dialect()}
	now := clock(ctx)
	keep := cmp.Or(s.Keep, 7*24*time.Hour)
	before := now.Add(-keep)
	if week := now.Add(-7 * 24 * time.Hour); week.After(before) {
		before = week
	}

	for _, table := range []string{"pulse_values", "pulse_entries"} {
		if _, err := conn.ExecContext(ctx, d.bind("delete from "+d.q(table)+" where "+d.q("timestamp")+" <= ?"), before.Unix()); err != nil {
			return err
		}
	}
	periodsStored, err := db.Select[struct {
		Period int64 `db:"period"`
	}](ctx, "select distinct "+d.q("period")+" from "+d.q("pulse_aggregates"))
	if err != nil {
		return err
	}
	for _, p := range periodsStored {
		oldest := max(now.Add(-time.Duration(p.Period)*time.Minute).Unix(), before.Unix())
		_, err := conn.ExecContext(ctx, d.bind("delete from "+d.q("pulse_aggregates")+" where "+d.q("period")+" = ? and "+d.q("bucket")+" <= ?"), p.Period, oldest)
		if err != nil {
			return err
		}
	}

	return nil
}

// Purge deletes the rows of types from the three tables, or every row when
// there are no types.
func (s *DatabaseStorage) Purge(ctx context.Context, types ...string) error {
	ctx = s.on(ctx)
	conn := db.From(ctx)
	d := sqlDialect{conn.Dialect()}
	for _, table := range []string{"pulse_values", "pulse_entries", "pulse_aggregates"} {
		query := "delete from " + d.q(table)
		var args []any
		if len(types) > 0 {
			query += " where " + d.q("type") + " in (" + placeholders(len(types)) + ")"
			args = anys(types)
		}
		if _, err := conn.ExecContext(ctx, d.bind(query), args...); err != nil {
			return err
		}
	}

	return nil
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

func anys[T any](values []T) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}

	return out
}

// Values returns the values of typ by key.
func (s *DatabaseStorage) Values(ctx context.Context, typ string, keys ...string) (map[string]StoredValue, error) {
	ctx = s.on(ctx)
	conn := db.From(ctx)
	d := sqlDialect{conn.Dialect()}
	query := "select " + d.q("timestamp") + ", " + d.q("key") + ", " + d.q("value") + " from " + d.q("pulse_values") + " where " + d.q("type") + " = ?"
	args := []any{typ}
	if len(keys) > 0 {
		query += " and " + d.q("key") + " in (" + placeholders(len(keys)) + ")"
		args = append(args, anys(keys)...)
	}
	rows, err := conn.QueryContext(ctx, d.bind(query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	values := map[string]StoredValue{}
	for rows.Next() {
		var v StoredValue
		if err := rows.Scan(&v.Timestamp, &v.Key, &v.Value); err != nil {
			return nil, err
		}
		values[v.Key] = v
	}

	return values, rows.Err()
}

// window is the time a dashboard query covers: the tail of raw entries
// before the oldest whole bucket, then the buckets.
type window struct {
	period             int64
	tailStart, tailEnd int64
	oldestBucket       int64
}

func windowOf(now time.Time, interval time.Duration) window {
	seconds := int64(interval.Seconds())
	period := seconds / 60
	if period <= 0 {
		period = 1
	}
	currentBucket := now.Unix() / period * period
	oldestBucket := currentBucket - seconds + period

	return window{
		period:       period,
		tailStart:    now.Unix() - seconds + 1,
		tailEnd:      oldestBucket - 1,
		oldestBucket: oldestBucket,
	}
}

// Graph returns 60 points of each type's aggregate over interval, by key,
// with every type present for every key.
func (s *DatabaseStorage) Graph(ctx context.Context, types []string, aggregate Aggregate, interval time.Duration) (Graph, error) {
	if err := aggregate.valid(); err != nil {
		return nil, err
	}
	ctx = s.on(ctx)
	conn := db.From(ctx)
	d := sqlDialect{conn.Dialect()}
	now := clock(ctx).Unix()
	const points = 60
	perPoint := int64(interval.Seconds()) / points
	if perPoint <= 0 {
		perPoint = 1
	}
	currentBucket := now / perPoint * perPoint
	firstBucket := currentBucket - (points-1)*perPoint

	graph := Graph{}
	if len(types) == 0 {
		return graph, nil
	}
	query := "select " + d.q("bucket") + ", " + d.q("type") + ", " + d.q("key") + ", " + d.q("value") +
		" from " + d.q("pulse_aggregates") +
		" where " + d.q("type") + " in (" + placeholders(len(types)) + ")" +
		" and " + d.q("aggregate") + " = ? and " + d.q("period") + " = ? and " + d.q("bucket") + " >= ?" +
		" order by " + d.q("bucket")
	args := append(anys(types), string(aggregate), int64(interval.Minutes()), firstBucket)
	rows, err := conn.QueryContext(ctx, d.bind(query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	padding := func() []GraphPoint {
		series := make([]GraphPoint, points)
		for i := range series {
			series[i].Bucket = time.Unix(firstBucket+int64(i)*perPoint, 0).UTC()
		}

		return series
	}
	for rows.Next() {
		var bucket int64
		var typ, key string
		var value float64
		if err := rows.Scan(&bucket, &typ, &key, &value); err != nil {
			return nil, err
		}
		byType, ok := graph[key]
		if !ok {
			byType = map[string][]GraphPoint{}
			for _, t := range types {
				byType[t] = padding()
			}
			graph[key] = byType
		}
		if i := (bucket - firstBucket) / perPoint; i >= 0 && i < points && (bucket-firstBucket)%perPoint == 0 {
			byType[typ][i].Value = &value
		}
	}

	return graph, rows.Err()
}

func (o Order) direction() string {
	if o.Ascending {
		return "asc"
	}

	return "desc"
}

func (o Order) limit() int {
	if o.Limit <= 0 {
		return 101
	}

	return o.Limit
}

// keyColumn selects a key_hash's key from pulse_entries, as PHP does.
func (d sqlDialect) keyColumn() string {
	return "(select " + d.q("key") + " from " + d.q("pulse_entries") + " as " + d.q("keys") +
		" where " + d.q("keys.key_hash") + " = " + d.q("aggregated.key_hash") + " " + d.limitOne() + ") as " + d.q("key")
}

func (d sqlDialect) limitOne() string {
	return "limit 1"
}

// combine returns how the aggregates of several rows are combined: counts
// are summed.
func combine(aggregate Aggregate) string {
	if aggregate == Count {
		return "sum"
	}

	return string(aggregate)
}

// Aggregate returns the aggregates of typ's keys over interval: the tail of
// raw entries before the oldest whole bucket, and the buckets after it.
func (s *DatabaseStorage) Aggregate(ctx context.Context, typ string, aggregates []Aggregate, interval time.Duration, order Order) ([]AggregateRow, error) {
	if len(aggregates) == 0 {
		return nil, fmt.Errorf("pulse: Aggregate needs at least one aggregate")
	}
	for _, aggregate := range aggregates {
		if err := aggregate.valid(); err != nil {
			return nil, err
		}
	}
	orderBy := Aggregate(cmp.Or(order.By, string(aggregates[0])))
	if !slices.Contains(aggregates, orderBy) {
		return nil, fmt.Errorf("pulse: can't order by %s, which isn't one of the aggregates", orderBy)
	}
	ctx = s.on(ctx)
	conn := db.From(ctx)
	d := sqlDialect{conn.Dialect()}
	w := windowOf(clock(ctx), interval)

	var args []any
	// Tail
	var tail []string
	for _, aggregate := range aggregates {
		expression := string(aggregate) + "(" + d.q("value") + ")"
		if aggregate == Count {
			expression = "count(*)"
		}
		tail = append(tail, expression+" as "+d.q(string(aggregate)))
	}
	results := "select " + d.q("key_hash") + ", " + strings.Join(tail, ", ") +
		" from " + d.q("pulse_entries") +
		" where " + d.q("type") + " = ? and " + d.q("timestamp") + " >= ? and " + d.q("timestamp") + " <= ?" +
		" group by " + d.q("key_hash")
	args = append(args, typ, w.tailStart, w.tailEnd)
	// Buckets
	for _, current := range aggregates {
		var columns []string
		for _, aggregate := range aggregates {
			if aggregate == current {
				columns = append(columns, combine(aggregate)+"("+d.q("value")+") as "+d.q(string(aggregate)))
			} else {
				columns = append(columns, "null as "+d.q(string(aggregate)))
			}
		}
		results += " union all select " + d.q("key_hash") + ", " + strings.Join(columns, ", ") +
			" from " + d.q("pulse_aggregates") +
			" where " + d.q("period") + " = ? and " + d.q("type") + " = ? and " + d.q("aggregate") + " = ? and " + d.q("bucket") + " >= ?" +
			" group by " + d.q("key_hash")
		args = append(args, w.period, typ, string(current), w.oldestBucket)
	}

	var combined, outer []string
	for _, aggregate := range aggregates {
		combined = append(combined, combine(aggregate)+"("+d.q(string(aggregate))+") as "+d.q(string(aggregate)))
		outer = append(outer, d.q(string(aggregate)))
	}
	query := "select " + d.keyColumn() + ", " + strings.Join(outer, ", ") + " from (" +
		"select " + d.q("key_hash") + ", " + strings.Join(combined, ", ") + " from (" + results + ") as " + d.q("results") +
		" group by " + d.q("key_hash") +
		" order by " + d.q(string(orderBy)) + " " + order.direction() +
		fmt.Sprintf(" limit %d", order.limit()) +
		") as " + d.q("aggregated")

	rows, err := conn.QueryContext(ctx, d.bind(query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []AggregateRow
	for rows.Next() {
		var key sql.NullString
		values := make([]sql.NullFloat64, len(aggregates))
		dest := []any{&key}
		for i := range values {
			dest = append(dest, &values[i])
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		row := AggregateRow{Key: key.String}
		for i, aggregate := range aggregates {
			var value *float64
			if values[i].Valid {
				value = &values[i].Float64
			}
			switch aggregate {
			case Count:
				row.Count = value
			case Min:
				row.Min = value
			case Max:
				row.Max = value
			case Sum:
				row.Sum = value
			case Avg:
				row.Avg = value
			}
		}
		result = append(result, row)
	}

	return result, rows.Err()
}

// AggregateTypes returns aggregate of each of types for each key over
// interval.
func (s *DatabaseStorage) AggregateTypes(ctx context.Context, types []string, aggregate Aggregate, interval time.Duration, order Order) ([]TypesRow, error) {
	if err := aggregate.valid(); err != nil {
		return nil, err
	}
	if len(types) == 0 {
		return nil, fmt.Errorf("pulse: AggregateTypes needs at least one type")
	}
	orderBy := cmp.Or(order.By, types[0])
	if !slices.Contains(types, orderBy) {
		return nil, fmt.Errorf("pulse: can't order by %s, which isn't one of the types", orderBy)
	}
	ctx = s.on(ctx)
	conn := db.From(ctx)
	d := sqlDialect{conn.Dialect()}
	w := windowOf(clock(ctx), interval)

	var args []any
	// Tail
	var tail []string
	for _, typ := range types {
		when := "case when (" + d.q("type") + " = ?) then " + d.q("value") + " else null end"
		if aggregate == Count {
			when = "case when (" + d.q("type") + " = ?) then 1 else null end"
		}
		tail = append(tail, string(aggregate)+"("+when+") as "+d.q(typ))
		args = append(args, typ)
	}
	results := "select " + d.q("key_hash") + ", " + strings.Join(tail, ", ") +
		" from " + d.q("pulse_entries") +
		" where " + d.q("type") + " in (" + placeholders(len(types)) + ") and " + d.q("timestamp") + " >= ? and " + d.q("timestamp") + " <= ?" +
		" group by " + d.q("key_hash")
	args = append(args, anys(types)...)
	args = append(args, w.tailStart, w.tailEnd)
	// Buckets
	var buckets []string
	for _, typ := range types {
		buckets = append(buckets, combine(aggregate)+"(case when ("+d.q("type")+" = ?) then "+d.q("value")+" else null end) as "+d.q(typ))
		args = append(args, typ)
	}
	results += " union all select " + d.q("key_hash") + ", " + strings.Join(buckets, ", ") +
		" from " + d.q("pulse_aggregates") +
		" where " + d.q("period") + " = ? and " + d.q("type") + " in (" + placeholders(len(types)) + ") and " + d.q("aggregate") + " = ? and " + d.q("bucket") + " >= ?" +
		" group by " + d.q("key_hash")
	args = append(args, w.period)
	args = append(args, anys(types)...)
	args = append(args, string(aggregate), w.oldestBucket)

	var combined, outer []string
	for _, typ := range types {
		combined = append(combined, combine(aggregate)+"("+d.q(typ)+") as "+d.q(typ))
		outer = append(outer, d.q(typ))
	}
	query := "select " + d.keyColumn() + ", " + strings.Join(outer, ", ") + " from (" +
		"select " + d.q("key_hash") + ", " + strings.Join(combined, ", ") + " from (" + results + ") as " + d.q("results") +
		" group by " + d.q("key_hash") +
		" order by " + d.q(orderBy) + " " + order.direction() +
		fmt.Sprintf(" limit %d", order.limit()) +
		") as " + d.q("aggregated")

	rows, err := conn.QueryContext(ctx, d.bind(query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []TypesRow
	for rows.Next() {
		var key sql.NullString
		values := make([]sql.NullFloat64, len(types))
		dest := []any{&key}
		for i := range values {
			dest = append(dest, &values[i])
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		row := TypesRow{Key: key.String, Types: map[string]*float64{}}
		for i, typ := range types {
			if values[i].Valid {
				row.Types[typ] = &values[i].Float64
			} else {
				row.Types[typ] = nil
			}
		}
		result = append(result, row)
	}

	return result, rows.Err()
}

// AggregateTotal returns aggregate of all of each type's keys over interval,
// by type. Types without data are left out.
func (s *DatabaseStorage) AggregateTotal(ctx context.Context, types []string, aggregate Aggregate, interval time.Duration) (map[string]float64, error) {
	if err := aggregate.valid(); err != nil {
		return nil, err
	}
	totals := map[string]float64{}
	if len(types) == 0 {
		return totals, nil
	}
	ctx = s.on(ctx)
	conn := db.From(ctx)
	d := sqlDialect{conn.Dialect()}
	w := windowOf(clock(ctx), interval)

	tail := string(aggregate) + "(" + d.q("value") + ")"
	if aggregate == Count {
		tail = "count(*)"
	}
	query := "select " + d.q("type") + ", " + combine(aggregate) + "(" + d.q(string(aggregate)) + ") as " + d.q(string(aggregate)) + " from (" +
		"select " + d.q("type") + ", " + tail + " as " + d.q(string(aggregate)) +
		" from " + d.q("pulse_entries") +
		" where " + d.q("type") + " in (" + placeholders(len(types)) + ") and " + d.q("timestamp") + " >= ? and " + d.q("timestamp") + " <= ?" +
		" group by " + d.q("type") +
		" union all select " + d.q("type") + ", " + combine(aggregate) + "(" + d.q("value") + ") as " + d.q(string(aggregate)) +
		" from " + d.q("pulse_aggregates") +
		" where " + d.q("period") + " = ? and " + d.q("type") + " in (" + placeholders(len(types)) + ") and " + d.q("aggregate") + " = ? and " + d.q("bucket") + " >= ?" +
		" group by " + d.q("type") +
		") as " + d.q("child") + " group by " + d.q("type")
	args := anys(types)
	args = append(args, w.tailStart, w.tailEnd, w.period)
	args = append(args, anys(types)...)
	args = append(args, string(aggregate), w.oldestBucket)

	rows, err := conn.QueryContext(ctx, d.bind(query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var typ string
		var value sql.NullFloat64
		if err := rows.Scan(&typ, &value); err != nil {
			return nil, err
		}
		if value.Valid {
			totals[typ] = value.Float64
		}
	}

	return totals, rows.Err()
}

var _ Storage = (*DatabaseStorage)(nil)
