package pulse

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/date"
	"go.laravel.com/web"
)

// The dashboard: dashboard.blade.php and its cards, rendered on the server.
// PHP's cards are Livewire components; here each card renders in the page,
// the period and sort selectors are links and forms, the page refreshes its
// cards every 5 seconds, and the graphs are inline SVG in place of Chart.js.

// period is the dashboard's selected period, as PHP's HasPeriod.
type period struct {
	value    string
	interval time.Duration
	humans   string
}

var dashboardPeriods = []struct {
	period
	label string
}{
	{period{"1_hour", time.Hour, "hour"}, "1h"},
	{period{"6_hours", 6 * time.Hour, "6 hours"}, "6h"},
	{period{"24_hours", 24 * time.Hour, "24 hours"}, "24h"},
	{period{"7_days", 7 * 24 * time.Hour, "7 days"}, "7d"},
}

func periodOf(value string) period {
	for _, p := range dashboardPeriods {
		if p.value == value {
			return p.period
		}
	}

	return dashboardPeriods[0].period
}

// Dashboard is the data of the pulse::dashboard view.
type Dashboard struct {
	Periods []PeriodLink
	// Servers is nil when no server has reported.
	Servers *ServersCard
	Usage   UsageCard
	Queues  QueuesCard
	Cache   CacheCard
	// SlowQueries, Exceptions, SlowRequests, SlowJobs and
	// SlowOutgoingRequests are the cards with tables.
	SlowQueries          TableCard
	Exceptions           TableCard
	SlowRequests         TableCard
	SlowJobs             TableCard
	SlowOutgoingRequests TableCard
}

// PeriodLink is a link of the period selector.
type PeriodLink struct {
	Label  string
	Href   string
	Active bool
}

// CardHeader is a card's id, title, details and size on the grid.
type CardHeader struct {
	ID      string
	Name    string
	Details string
	Cols    string
	Rows    int
	Select  *Select
}

// Select is a card's sort selector: a form that keeps the rest of the query.
type Select struct {
	Name     string
	Label    string
	Hidden   []HiddenInput
	Options  []Option
	Selected string
}

// HiddenInput is a query value a selector keeps.
type HiddenInput struct{ Name, Value string }

// Option is a choice of a [Select].
type Option struct {
	Value, Label string
	Selected     bool
}

// TableCard is a card that lists keys with their counts and slowest or
// latest times.
type TableCard struct {
	CardHeader
	Columns []Column
	Rows    [][]Cell
	Limited bool
}

// Column is a table's heading.
type Column struct {
	Name, Class, Width string
}

// Cell is a table cell. Kind picks how it shows: code (Text, with Lines
// under it), badge (an HTTP method), count, slowest, or text.
type Cell struct {
	Kind  string
	Class string
	Text  string
	Lines []string
	// Title is a count's tooltip when it's sampled.
	Title string
	// Approximate marks a count scaled up from a sample.
	Approximate bool
	// Badge is a method badge's colors.
	Badge string
}

// UsageCard is the Application Usage card.
type UsageCard struct {
	CardHeader
	Users []UsageUser
}

// UsageUser is a user and their count.
type UsageUser struct {
	User
	Count       string
	Title       string
	Approximate bool
}

// QueuesCard is the Queues card.
type QueuesCard struct {
	CardHeader
	Legend []QueueLine
	Queues []QueueChart
}

// QueueLine is a line of the Queues card's legend.
type QueueLine struct{ Type, Label, Color string }

// QueueChart is a queue's chart.
type QueueChart struct {
	Name  string
	Chart Chart
}

// Chart is an SVG line chart.
type Chart struct {
	Lines []ChartLine
}

// ChartLine is a line of a chart: SVG polyline points.
type ChartLine struct {
	Color  string
	Points string
}

// CacheCard is the Cache card.
type CacheCard struct {
	TableCard
	Hits, Misses, HitRate string
	Empty                 bool
}

// ServersCard is the Servers card.
type ServersCard struct {
	Servers []ServerRow
	Padding string
}

// ServerRow is a server's readings.
type ServerRow struct {
	Name, Ago   string
	Recent      bool
	CPU         int
	CPUChart    Chart
	MemoryUsed  string
	MemoryTotal string
	MemoryChart Chart
	Storage     []StorageRow
}

// StorageRow is a disk of a server.
type StorageRow struct {
	Directory, Used, Total string
	Percent                string
}

// dashboardQuery is the query string: the period and each card's sort, as
// PHP's #[Url] properties keep them.
type dashboardQuery struct {
	values url.Values
	order  []string
}

func parseQuery(r *web.Request) dashboardQuery {
	q := dashboardQuery{values: r.URL.Query()}
	for _, pair := range strings.Split(r.URL.RawQuery, "&") {
		name, _, _ := strings.Cut(pair, "=")
		if name, err := url.QueryUnescape(name); err == nil && name != "" && !slices.Contains(q.order, name) {
			q.order = append(q.order, name)
		}
	}

	return q
}

func (q dashboardQuery) get(name string) string {
	return q.values.Get(name)
}

// with returns the query string with name set to value, or without name when
// value is "".
func (q dashboardQuery) with(name, value string) string {
	values := url.Values{}
	for key, list := range q.values {
		values[key] = slices.Clone(list)
	}
	if value == "" {
		values.Del(name)
	} else {
		values.Set(name, value)
	}
	if len(values) == 0 {
		return "?"
	}

	return "?" + values.Encode()
}

func (q dashboardQuery) hidden(except string) []HiddenInput {
	var inputs []HiddenInput
	for _, name := range q.order {
		if name == except {
			continue
		}
		for _, value := range q.values[name] {
			inputs = append(inputs, HiddenInput{Name: name, Value: value})
		}
	}

	return inputs
}

func (q dashboardQuery) sort(name, label string, options [][2]string) (*Select, string) {
	selected := options[0][0]
	if given := q.get(name); slices.ContainsFunc(options, func(o [2]string) bool { return o[0] == given }) {
		selected = given
	}
	s := &Select{Name: name, Label: label, Hidden: q.hidden(name), Selected: selected}
	for _, o := range options {
		s.Options = append(s.Options, Option{Value: o[0], Label: o[1], Selected: o[0] == selected})
	}

	return s, selected
}

// number formats a whole number with thousands separators, as PHP's
// number_format does.
func number(value float64) string {
	rounded := int64(math.Round(value))
	digits := strconv.FormatInt(max(rounded, -rounded), 10)
	var b strings.Builder
	for i, digit := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(digit)
	}
	if rounded < 0 {
		return "-" + b.String()
	}

	return b.String()
}

// friendlySize formats megabytes as MB, GB or TB.
func friendlySize(mb float64, precision int) string {
	switch {
	case mb >= 1024*1024:
		return strconv.FormatFloat(mb/1024/1024, 'f', precision, 64) + "TB"
	case mb >= 1024:
		return strconv.FormatFloat(mb/1024, 'f', precision, 64) + "GB"
	}

	return strconv.FormatFloat(mb, 'f', precision, 64) + "MB"
}

// ago formats how long ago a timestamp was, as Carbon's diffForHumans does.
func ago(now time.Time, timestamp int64) string {
	seconds := max(now.Unix()-timestamp, 0)
	var amount int64
	var unit string
	switch {
	case seconds < 60:
		amount, unit = seconds, "second"
	case seconds < 3600:
		amount, unit = seconds/60, "minute"
	case seconds < 86400:
		amount, unit = seconds/3600, "hour"
	case seconds < 604800:
		amount, unit = seconds/86400, "day"
	case seconds < 2629746:
		amount, unit = seconds/604800, "week"
	case seconds < 31556952:
		amount, unit = seconds/2629746, "month"
	default:
		amount, unit = seconds/31556952, "year"
	}
	amount = max(amount, 1)
	if amount != 1 {
		unit += "s"
	}

	return fmt.Sprintf("%d %s ago", amount, unit)
}

func countCell(count *float64, rate float64) Cell {
	value := 0.0
	if count != nil {
		value = *count
	}
	cell := Cell{Kind: "count", Class: tdNumeric + " text-gray-700 dark:text-gray-300 font-bold", Text: number(value)}
	if rate > 0 && rate < 1 {
		cell.Approximate = true
		cell.Title = fmt.Sprintf("Sample rate: %s, Raw value: %s", strconv.FormatFloat(rate, 'f', -1, 64), number(value))
		cell.Text = number(value * (1 / rate))
	}

	return cell
}

func slowestCell(slowest *float64) Cell {
	cell := Cell{Kind: "slowest", Class: tdNumeric + " text-gray-700 dark:text-gray-300"}
	switch {
	case slowest == nil:
		cell.Text = "Unknown"
	case *slowest < 1:
		cell.Text = "<1"
	default:
		cell.Text = number(*slowest)
	}

	return cell
}

const (
	td        = "first:rounded-l-md last:rounded-r-md text-sm bg-gray-50 dark:bg-gray-800/50 first:pl-3 last:pr-3 px-1 @sm:px-3 py-3"
	tdNumeric = td + " text-right tabular-nums whitespace-nowrap"
)

func methodBadge(method string) string {
	switch method {
	case "GET", "OPTIONS":
		return "text-purple-400 dark:text-purple-300 bg-purple-50 dark:bg-purple-900 border-purple-200 dark:border-purple-700"
	case "POST", "PUT", "PATCH":
		return "text-blue-400 dark:text-blue-300 bg-blue-50 dark:bg-blue-900 border-blue-200 dark:border-blue-700"
	case "DELETE":
		return "text-red-400 dark:text-red-300 bg-red-50 dark:bg-red-900 border-red-200 dark:border-red-700"
	}

	return "text-gray-400 dark:text-gray-100 bg-gray-50 dark:bg-gray-700 border-gray-200 dark:border-gray-500"
}

// chart draws points as polylines in a 100 by 40 box, scaled to highest, or
// to the highest point when highest is 0.
func chart(highest float64, lines ...chartLine) Chart {
	if highest <= 0 {
		for _, line := range lines {
			for _, point := range line.points {
				if point.Value != nil {
					highest = math.Max(highest, *point.Value)
				}
			}
		}
	}
	if highest <= 0 {
		highest = 1
	}
	var c Chart
	for _, line := range lines {
		count := max(len(line.points), 2) - 1
		coordinates := make([]string, len(line.points))
		for i, point := range line.points {
			value := 0.0
			if point.Value != nil {
				value = math.Min(*point.Value, highest)
			}
			coordinates[i] = fmt.Sprintf("%.2f,%.2f", float64(i)*100/float64(count), 39-value/highest*38)
		}
		c.Lines = append(c.Lines, ChartLine{Color: line.color, Points: strings.Join(coordinates, " ")})
	}

	return c
}

// chartLine is a line to draw: its color and points.
type chartLine struct {
	color  string
	points []GraphPoint
}

func thresholdDetails(t Threshold, p period) string {
	if len(t.Patterns) > 0 {
		return "past " + p.humans
	}

	return fmt.Sprintf("%dms threshold, past %s", t.Default, p.humans)
}

// decodeKey reads a key that's a JSON array of strings, such as a slow
// request's method, path and handler.
func decodeKey(key string) []string {
	var parts []any
	if err := json.Unmarshal([]byte(key), &parts); err != nil {
		return nil
	}
	decoded := make([]string, len(parts))
	for i, part := range parts {
		if text, ok := part.(string); ok {
			decoded[i] = text
		}
	}

	return decoded
}

func part(parts []string, i int) string {
	if i < len(parts) {
		return parts[i]
	}

	return ""
}

// dashboard reads what each card shows.
func (p *Pulse) dashboard(r *web.Request) (Dashboard, error) {
	q := parseQuery(r)
	selected := periodOf(q.get("period"))
	var d Dashboard
	for _, option := range dashboardPeriods {
		value := option.value
		if value == "1_hour" {
			value = ""
		}
		d.Periods = append(d.Periods, PeriodLink{Label: option.label, Href: q.with("period", value), Active: option.value == selected.value})
	}

	var err error
	if d.Servers, err = p.serversCard(r, selected); err != nil {
		return d, err
	}
	if d.Usage, err = p.usageCard(r, q, selected); err != nil {
		return d, err
	}
	if d.Queues, err = p.queuesCard(r, selected); err != nil {
		return d, err
	}
	if d.Cache, err = p.cacheCard(r, selected); err != nil {
		return d, err
	}
	if d.SlowQueries, err = p.slowQueriesCard(r, q, selected); err != nil {
		return d, err
	}
	if d.Exceptions, err = p.exceptionsCard(r, q, selected); err != nil {
		return d, err
	}
	if d.SlowRequests, err = p.requestsCard(r, q, selected, false); err != nil {
		return d, err
	}
	if d.SlowJobs, err = p.slowJobsCard(r, q, selected); err != nil {
		return d, err
	}
	if d.SlowOutgoingRequests, err = p.requestsCard(r, q, selected, true); err != nil {
		return d, err
	}

	return d, nil
}

// serversCard is Livewire\Servers.
func (p *Pulse) serversCard(r *web.Request, selected period) (*ServersCard, error) {
	graph, err := p.Graph(r, []string{"cpu", "memory"}, Avg, selected.interval)
	if err != nil {
		return nil, err
	}
	systems, err := p.Values(r, "system")
	if err != nil {
		return nil, err
	}
	if len(systems) == 0 {
		return nil, nil
	}
	now := date.Now(r)
	card := &ServersCard{}
	for slug, system := range systems {
		var reading systemReading
		if json.Unmarshal([]byte(system.Value), &reading) != nil {
			continue
		}
		row := ServerRow{
			Name:        cmp.Or(reading.Name, slug),
			Ago:         ago(now, system.Timestamp),
			Recent:      system.Timestamp > now.Unix()-30,
			CPU:         reading.CPU,
			CPUChart:    chart(100, chartLine{"#9333ea", graph[slug]["cpu"]}),
			MemoryUsed:  friendlySize(float64(reading.MemoryUsed), 1),
			MemoryTotal: friendlySize(float64(reading.MemoryTotal), 1),
			MemoryChart: chart(float64(reading.MemoryTotal), chartLine{"#9333ea", graph[slug]["memory"]}),
		}
		for _, disk := range reading.Storage {
			percent := 0.0
			if disk.Total > 0 {
				percent = float64(disk.Used) / float64(disk.Total) * 100
			}
			row.Storage = append(row.Storage, StorageRow{
				Directory: disk.Directory,
				Used:      friendlySize(float64(disk.Used), 0),
				Total:     friendlySize(float64(disk.Total), 0),
				Percent:   strconv.FormatFloat(percent, 'f', 1, 64),
			})
		}
		card.Servers = append(card.Servers, row)
	}
	slices.SortFunc(card.Servers, func(a, b ServerRow) int { return cmp.Compare(a.Name, b.Name) })
	if len(card.Servers) > 1 {
		card.Padding = "py-2"
	}

	return card, nil
}

// usageCard is Livewire\Usage.
func (p *Pulse) usageCard(r *web.Request, q dashboardQuery, selected period) (UsageCard, error) {
	sel, kind := q.sort("usage", "Top 10 users", [][2]string{
		{"requests", "making requests"},
		{"slow_requests", "experiencing slow endpoints"},
		{"jobs", "dispatching jobs"},
	})
	cfg := &p.config.Recorders
	typ, name, rate := "user_request", "Top 10 Users Making Requests", cfg.UserRequests.SampleRate
	details := "past " + selected.humans
	switch kind {
	case "slow_requests":
		typ, name, rate = "slow_user_request", "Top 10 Users Experiencing Slow Endpoints", cfg.SlowRequests.SampleRate
		details = thresholdDetails(cfg.SlowRequests.Threshold, selected)
	case "jobs":
		typ, name, rate = "user_job", "Top 10 Users Dispatching Jobs", cfg.UserJobs.SampleRate
	}
	card := UsageCard{CardHeader: CardHeader{ID: "usage", Name: name, Details: details, Cols: "4", Rows: 2, Select: sel}}

	counts, err := p.Aggregate(r, typ, []Aggregate{Count}, selected.interval, Order{Limit: 10})
	if err != nil {
		return card, err
	}
	ids := make([]string, 0, len(counts))
	for _, row := range counts {
		ids = append(ids, row.Key)
	}
	users := p.resolveUsers(r, ids)
	for _, row := range counts {
		cell := countCell(row.Count, rate)
		card.Users = append(card.Users, UsageUser{User: users[row.Key], Count: cell.Text, Title: cell.Title, Approximate: cell.Approximate})
	}

	return card, nil
}

// queueLines are the Queues card's lines: the reading, its label, and its
// color.
var queueLines = []QueueLine{
	{"queued", "Queued", "rgba(107,114,128,0.5)"},
	{"processing", "Processing", "rgba(147,51,234,0.5)"},
	{"released", "Released", "#eab308"},
	{"processed", "Processed", "#9333ea"},
	{"failed", "Failed", "#e11d48"},
}

// queuesCard is Livewire\Queues.
func (p *Pulse) queuesCard(r *web.Request, selected period) (QueuesCard, error) {
	card := QueuesCard{CardHeader: CardHeader{ID: "queues", Name: "Queues", Details: "past " + selected.humans, Cols: "4", Rows: 1}, Legend: queueLines}
	types := make([]string, len(queueLines))
	for i, line := range queueLines {
		types[i] = line.Type
	}
	graph, err := p.Graph(r, types, Count, selected.interval)
	if err != nil {
		return card, err
	}
	connections := map[string]bool{}
	for queue := range graph {
		connection, _, _ := strings.Cut(queue, ":")
		connections[connection] = true
	}
	for _, queue := range slices.Sorted(func(yield func(string) bool) {
		for key := range graph {
			if !yield(key) {
				return
			}
		}
	}) {
		label := queue
		if _, name, ok := strings.Cut(queue, ":"); ok && len(connections) <= 1 {
			label = name
		}
		lines := make([]chartLine, len(queueLines))
		for i, line := range queueLines {
			lines[i] = chartLine{line.Color, graph[queue][line.Type]}
		}
		card.Queues = append(card.Queues, QueueChart{Name: label, Chart: chart(0, lines...)})
	}

	return card, nil
}

func hitRate(hits, misses float64) string {
	if hits+misses <= 0 {
		return "0%"
	}

	return strconv.FormatFloat(hits/(hits+misses)*100, 'f', 2, 64) + "%"
}

func valueOf(value *float64) float64 {
	if value == nil {
		return 0
	}

	return *value
}

// cacheCard is Livewire\Cache.
func (p *Pulse) cacheCard(r *web.Request, selected period) (CacheCard, error) {
	types := []string{"cache_hit", "cache_miss"}
	card := CacheCard{TableCard: TableCard{
		CardHeader: CardHeader{ID: "cache", Name: "Cache", Details: "past " + selected.humans, Cols: "4", Rows: 1},
		Columns: []Column{
			{Name: "Key", Width: "100%"},
			{Name: "Hits", Class: "text-right", Width: "0%"},
			{Name: "Misses", Class: "text-right", Width: "0%"},
			{Name: "Hit Rate", Class: "text-right whitespace-nowrap", Width: "0%"},
		},
	}}
	totals, err := p.AggregateTotal(r, types, Count, selected.interval)
	if err != nil {
		return card, err
	}
	keys, err := p.AggregateTypes(r, types, Count, selected.interval, Order{})
	if err != nil {
		return card, err
	}
	hits, misses := totals["cache_hit"], totals["cache_miss"]
	card.Hits, card.Misses, card.HitRate = number(hits), number(misses), hitRate(hits, misses)
	card.Empty = hits+misses == 0
	bold := tdNumeric + " text-gray-700 dark:text-gray-300 font-bold"
	for _, row := range keys {
		h, m := valueOf(row.Types["cache_hit"]), valueOf(row.Types["cache_miss"])
		card.Rows = append(card.Rows, []Cell{
			{Kind: "code", Class: td + " max-w-[1px]", Text: row.Key},
			{Kind: "text", Class: bold, Text: number(h)},
			{Kind: "text", Class: bold, Text: number(m)},
			{Kind: "text", Class: bold, Text: hitRate(h, m)},
		})
	}
	card.limit()

	return card, nil
}

// limit keeps 100 rows, noting when there were more.
func (c *TableCard) limit() {
	if len(c.Rows) > 100 {
		c.Rows, c.Limited = c.Rows[:100], true
	}
}

var slowOrders = [][2]string{{"slowest", "slowest"}, {"count", "count"}}

func slowOrder(selected string) Order {
	if selected == "count" {
		return Order{By: string(Count)}
	}

	return Order{By: string(Max)}
}

// slowQueriesCard is Livewire\SlowQueries.
func (p *Pulse) slowQueriesCard(r *web.Request, q dashboardQuery, selected period) (TableCard, error) {
	cfg := &p.config.Recorders.SlowQueries
	sel, order := q.sort("slow-queries", "Sort by", slowOrders)
	card := TableCard{
		CardHeader: CardHeader{ID: "slow-queries", Name: "Slow Queries", Details: thresholdDetails(cfg.Threshold, selected), Cols: "8", Rows: 1, Select: sel},
		Columns:    []Column{{Name: "Query", Width: "100%"}, {Name: "Count", Class: "text-right", Width: "0%"}, {Name: "Slowest", Class: "text-right", Width: "0%"}},
	}
	rows, err := p.Aggregate(r, "slow_query", []Aggregate{Max, Count}, selected.interval, slowOrder(order))
	if err != nil {
		return card, err
	}
	for _, row := range rows {
		parts := decodeKey(row.Key)
		sql, location := part(parts, 0), part(parts, 1)
		var lines []string
		if location != "" {
			lines = append(lines, location)
		}
		if len(cfg.Threshold.Patterns) > 0 {
			lines = append(lines, fmt.Sprintf("%dms threshold", p.recorders.queriesThreshold.of(sql)))
		}
		card.Rows = append(card.Rows, []Cell{
			{Kind: "code", Class: td + " truncate max-w-[1px]", Text: sql, Lines: lines},
			countCell(row.Count, cfg.SampleRate),
			slowestCell(row.Max),
		})
	}
	card.limit()

	return card, nil
}

// exceptionsCard is Livewire\Exceptions.
func (p *Pulse) exceptionsCard(r *web.Request, q dashboardQuery, selected period) (TableCard, error) {
	cfg := &p.config.Recorders.Exceptions
	sel, order := q.sort("exceptions", "Sort by", [][2]string{{"count", "count"}, {"latest", "latest"}})
	card := TableCard{
		CardHeader: CardHeader{ID: "exceptions", Name: "Exceptions", Details: "past " + selected.humans, Cols: "6", Rows: 1, Select: sel},
		Columns:    []Column{{Name: "Type", Width: "100%"}, {Name: "Latest", Class: "text-right", Width: "0%"}, {Name: "Count", Class: "text-right", Width: "0%"}},
	}
	by := Count
	if order == "latest" {
		by = Max
	}
	rows, err := p.Aggregate(r, "exception", []Aggregate{Max, Count}, selected.interval, Order{By: string(by)})
	if err != nil {
		return card, err
	}
	now := date.Now(r)
	for _, row := range rows {
		parts := decodeKey(row.Key)
		var lines []string
		if location := part(parts, 1); location != "" {
			lines = append(lines, location)
		}
		latest := ""
		if row.Max != nil {
			latest = ago(now, int64(*row.Max))
		}
		card.Rows = append(card.Rows, []Cell{
			{Kind: "code", Class: td + " overflow-hidden max-w-[1px]", Text: part(parts, 0), Lines: lines},
			{Kind: "text", Class: tdNumeric + " text-gray-700 dark:text-gray-300", Text: latest},
			countCell(row.Count, cfg.SampleRate),
		})
	}
	card.limit()

	return card, nil
}

// requestsCard is Livewire\SlowRequests, or Livewire\SlowOutgoingRequests.
func (p *Pulse) requestsCard(r *web.Request, q dashboardQuery, selected period, outgoing bool) (TableCard, error) {
	id, name, typ, column := "slow-requests", "Slow Requests", "slow_request", "Route"
	cfg := p.config.Recorders.SlowRequests.Threshold
	rate := p.config.Recorders.SlowRequests.SampleRate
	compiled := p.recorders.requestsThreshold
	if outgoing {
		id, name, typ, column = "slow-outgoing-requests", "Slow Outgoing Requests", "slow_outgoing_request", "URI"
		cfg = p.config.Recorders.SlowOutgoingRequests.Threshold
		rate = p.config.Recorders.SlowOutgoingRequests.SampleRate
		compiled = p.recorders.outgoingThreshold
	}
	sel, order := q.sort(id, "Sort by", slowOrders)
	card := TableCard{
		CardHeader: CardHeader{ID: id, Name: name, Details: thresholdDetails(cfg, selected), Cols: "6", Rows: 1, Select: sel},
		Columns: []Column{
			{Name: "Method", Width: "0%"}, {Name: column, Width: "100%"},
			{Name: "Count", Class: "text-right", Width: "0%"}, {Name: "Slowest", Class: "text-right", Width: "0%"},
		},
	}
	rows, err := p.Aggregate(r, typ, []Aggregate{Max, Count}, selected.interval, slowOrder(order))
	if err != nil {
		return card, err
	}
	for _, row := range rows {
		parts := decodeKey(row.Key)
		method, uri, via := part(parts, 0), part(parts, 1), part(parts, 2)
		var lines []string
		if via != "" {
			lines = append(lines, via)
		}
		if len(cfg.Patterns) > 0 {
			lines = append(lines, fmt.Sprintf("%dms threshold", compiled.of(uri)))
		}
		card.Rows = append(card.Rows, []Cell{
			{Kind: "badge", Class: td, Text: method, Badge: methodBadge(method)},
			{Kind: "code", Class: td + " overflow-hidden max-w-[1px]", Text: uri, Lines: lines},
			countCell(row.Count, rate),
			slowestCell(row.Max),
		})
	}
	card.limit()

	return card, nil
}

// slowJobsCard is Livewire\SlowJobs.
func (p *Pulse) slowJobsCard(r *web.Request, q dashboardQuery, selected period) (TableCard, error) {
	cfg := &p.config.Recorders.SlowJobs
	sel, order := q.sort("slow-jobs", "Sort by", slowOrders)
	card := TableCard{
		CardHeader: CardHeader{ID: "slow-jobs", Name: "Slow Jobs", Details: thresholdDetails(cfg.Threshold, selected), Cols: "6", Rows: 1, Select: sel},
		Columns:    []Column{{Name: "Job", Width: "100%"}, {Name: "Count", Class: "text-right", Width: "0%"}, {Name: "Slowest", Class: "text-right", Width: "0%"}},
	}
	rows, err := p.Aggregate(r, "slow_job", []Aggregate{Max, Count}, selected.interval, slowOrder(order))
	if err != nil {
		return card, err
	}
	for _, row := range rows {
		var lines []string
		if len(cfg.Threshold.Patterns) > 0 {
			lines = append(lines, fmt.Sprintf("%dms threshold", p.recorders.slowJobsThreshold.of(row.Key)))
		}
		card.Rows = append(card.Rows, []Cell{
			{Kind: "code", Class: td + " overflow-hidden max-w-[1px]", Text: row.Key, Lines: lines},
			countCell(row.Count, cfg.SampleRate),
			slowestCell(row.Max),
		})
	}
	card.limit()

	return card, nil
}
