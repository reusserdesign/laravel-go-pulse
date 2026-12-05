# Pulse for Laravel for Go

At-a-glance insights into your [Laravel for Go](https://go.laravel.com) application's performance and usage, after [Laravel Pulse](https://github.com/laravel/pulse): slow requests, slow queries, slow jobs, slow outgoing requests, exceptions, queue throughput, cache hits and misses, your servers' CPU, memory and disk, and your most active users, on a dashboard at `/pulse`.

It keeps Laravel Pulse's three tables (`pulse_values`, `pulse_entries` and `pulse_aggregates`), its bucketed aggregates (periods of 60, 360, 1440 and 10080 minutes with `count`, `min`, `max`, `sum` and `avg`), its entry types and keys, and its environment variables, so a PHP and a Go application can share one Pulse database.

## Install

```shell
go get github.com/reusserdesign/laravel-go-pulse
```

In `bootstrap/app.go`, install the package for your user type, and hand it the hooks Laravel for Go's options take for queries, the HTTP client, and the cache:

```go
import (
	pulse "github.com/reusserdesign/laravel-go-pulse"
	"go.laravel.com/redis"
)

func Options() laravel.Options {
	monitor := pulse.New[models.User]()

	return laravel.Options{
		Packages:      []laravel.Package{monitor},
		QueryListener: monitor.QueryListener,             // Slow Queries
		HTTP:          monitor.HTTP,                      // Slow Outgoing Requests
		Cache:         monitor.CacheStore(yourCacheStore), // Cache Interactions
		// ...
	}
}
```

Each hook is optional: leave one out and its card stays empty. Then run the migration, and `pulse:check` on each server under a process monitor:

```shell
laravel migrate
laravel pulse:check
```

Pulse stores its data in SQLite, PostgreSQL, MySQL or MariaDB.

## Configuration

| Variable | Default | |
| --- | --- | --- |
| `PULSE_ENABLED` | `true` | When false, nothing is recorded |
| `PULSE_PATH` | `pulse` | Where the dashboard lives |
| `PULSE_DOMAIN` | none | The host the dashboard answers on |
| `PULSE_STORAGE_DRIVER` | `database` | The only one built in |
| `PULSE_STORAGE_KEEP` | `7 days` | At most seven days |
| `PULSE_DB_CONNECTION` | the default | The connection Pulse reads and writes |
| `PULSE_INGEST_DRIVER` | `storage` | `storage` or `redis`; the `null` ingest is set in code, since `null` reads as unset |
| `PULSE_INGEST_BUFFER` | `5000` | Entries waiting before Pulse ingests without waiting for the next flush |
| `PULSE_INGEST_KEEP` | `7 days` | How long the Redis stream keeps items, or how many as a whole number |
| `PULSE_REDIS_CONNECTION` | the default | The Redis connection of the stream |
| `PULSE_CACHE_DRIVER` | the default | The cache store of `pulse:check`'s throttling and lock, and the restart signal |
| `PULSE_SERVER_NAME`, `PULSE_SERVER_DIRECTORIES` | host name, `/` | The Servers recorder. Directories are separated by colons. |
| `PULSE_SLOW_REQUESTS_ENABLED`, `_SAMPLE_RATE`, `_THRESHOLD` | `true`, `1`, `1000` | |
| `PULSE_USER_REQUESTS_ENABLED`, `_SAMPLE_RATE` | `true`, `1` | |
| `PULSE_SLOW_QUERIES_ENABLED`, `_SAMPLE_RATE`, `_THRESHOLD`, `_LOCATION`, `_MAX_QUERY_LENGTH` | `true`, `1`, `1000`, `true`, none | |
| `PULSE_SLOW_JOBS_ENABLED`, `_SAMPLE_RATE`, `_THRESHOLD` | `true`, `1`, `1000` | |
| `PULSE_SLOW_OUTGOING_REQUESTS_ENABLED`, `_SAMPLE_RATE`, `_THRESHOLD` | `true`, `1`, `1000` | |
| `PULSE_EXCEPTIONS_ENABLED`, `_SAMPLE_RATE`, `_LOCATION` | `true`, `1`, `true` | |
| `PULSE_QUEUES_ENABLED`, `_SAMPLE_RATE` | `true`, `1` | |
| `PULSE_CACHE_INTERACTIONS_ENABLED`, `_SAMPLE_RATE` | `true`, `1` | |
| `PULSE_USER_JOBS_ENABLED`, `_SAMPLE_RATE` | `true`, `1` | |

Thresholds are in milliseconds and sample rates from 0 to 1; the dashboard scales sampled counts back up with a `~`. Change the rest in code, such as each recorder's `Ignore` patterns, per-pattern thresholds, and `Groups`. Patterns are PHP regular expressions with their delimiters, such as `#^/api#` or `/^illuminate:/i`, in Go's RE2 syntax, which has no backreferences:

```go
pulse.New[models.User](func(cfg *pulse.Config) {
	cfg.Recorders.SlowRequests.Ignore = append(cfg.Recorders.SlowRequests.Ignore, "#^/health#")
	cfg.Recorders.SlowRequests.Threshold.Patterns = []pulse.PatternThreshold{{Pattern: "#^/admin#", Milliseconds: 500}}
	cfg.Recorders.SlowOutgoingRequests.Groups = []pulse.Group{{Pattern: `#^https://api\.github\.com/repos/.*$#`, Replacement: "api.github.com/repos/*"}}
	cfg.Recorders.Servers.DetectCPU = func() (int, error) { return readCPU() }
})
```

The defaults match PHP's: the dashboard and Telescope are ignored by the request recorders, Pulse's and Telescope's tables by the query recorder, and `pulse.DefaultVendorCacheKeys()` by the cache recorder. A bad pattern or setting stops the application from starting.

## Dashboard

`GET /pulse` (named `pulse`) is in the web group. As PHP's `viewPulse` gate does, it lets only the `local` environment in until you set the gate. `user` is nil for guests:

```go
pulse.New[models.User]().Gate(func(r *web.Request, user *models.User) bool {
	return user != nil && user.IsAdmin()
})
```

The page shows PHP's cards in PHP's layout with Pulse's own stylesheet: Servers, Application Usage, Queues, Cache, Slow Queries, Exceptions, Slow Requests, Slow Jobs and Slow Outgoing Requests, with the period selector and each card's sort kept in the query string. It refreshes its cards every 5 seconds. Its `<style>` and `<script>` tags carry the request's CSP nonce, and it has no inline handlers or styles.

The Application Usage card finds users with `auth.ModelUsers` and shows their `Name`, `Email` and `Avatar` fields, with a Gravatar when there's no avatar. Show them your own way with `.Users(func(ctx, ids) (map[string]pulse.User, error) { ... })`. `.IgnoreRoutes()` leaves the route out, so you can register `monitor.Dashboard` behind `monitor.Authorize()` or your own middleware. Publish the view to change it: `laravel vendor:publish pulse dashboard`.

## Recorders

| Recorder | Records | Hook |
| --- | --- | --- |
| Servers | CPU, memory and disks every 15 seconds of `pulse:check` | `SharedBeat` listener |
| Slow Requests | requests slower than the threshold, by method, route and handler | global middleware |
| User Requests | requests by each signed-in user | global middleware |
| Slow Queries | queries slower than the threshold, by SQL and the code that ran them | `monitor.QueryListener` |
| Slow Jobs | job attempts slower than the threshold | `queue.JobProcessed` listener |
| Queues | processed, released and failed jobs by connection and queue | `queue.JobProcessed` listener |
| Exceptions | reported errors, by type and location | the error report hook |
| Cache Interactions | hits and misses by key | `monitor.CacheStore` |
| Slow Outgoing Requests | HTTP client requests slower than the threshold, by method and URL | `monitor.HTTP` or `monitor.Transport` |

The request recorders read the user from the session, or from `auth.WithUser`. For routes that authenticate by token, call `pulse.RememberUser(r, id)`, or add `pulse.RememberUserMiddleware` after the authenticating middleware.

Record your own entries and values as PHP's `Pulse::record` and `Pulse::set` do:

```go
pulse.Record(ctx, pulse.NewEntry("user_sale", userID).WithValue(amount).Sum().Count())
pulse.Set(ctx, pulse.NewValue("deployment", "web", sha))
```

Entries are buffered and ingested once a second by a tick in servers, workers and long-running commands, and as they shut down. `pulse.From(ctx)` also offers `Lazy`, `Filter`, `StopRecording`, `StartRecording`, `Flush`, `Ingest`, `Report` and `HandleErrorsUsing`, and reads what's stored with `Values`, `Graph`, `Aggregate`, `AggregateTypes` and `AggregateTotal`. `pulse.Ignore(ctx)` records nothing done with that context. Listen to `pulse.SharedBeat` (every server) and `pulse.IsolatedBeat` (one server) to record readings of your own from `pulse:check`.

## Commands

| Command | |
| --- | --- |
| `pulse:check [--once]` | Take a snapshot of the server every second until `pulse:restart`. |
| `pulse:work [--stop-when-empty]` | Move the Redis stream's items to storage, and trim storage every 10 minutes. |
| `pulse:restart` | Stop running `pulse:check` and `pulse:work` commands after their current beat. |
| `pulse:clear [--type=...]... [--force]`, `pulse:purge` | Delete all Pulse data, or only the types given. Asks first in production unless `--force`. |

## Differences from Laravel Pulse

- The dashboard is server-rendered Go templates, as there's no Livewire: selectors are links and forms, the cards refresh by fetching the page's `cards` fragment, and graphs are inline SVG instead of Chart.js. Custom cards, card `cols`/`rows`/`expand` and `Pulse::css()` aren't ported.
- `viewPulse` is `Package.Gate`, and the dashboard's middleware is the web group plus `Package.Authorize`, not a `pulse.middleware` list.
- Laravel for Go has no events for queued jobs, jobs starting, or cache reads, so: the Queues card has no `queued` or `processing` lines, the User Jobs recorder records nothing on its own (its card shows what a PHP application writes), and cache reads are seen through the store `monitor.CacheStore` wraps.
- Slow requests' "via" is the route's handler, such as `app/handlers/orders.Show`. Exception types are Go type names, such as `*fs.PathError`, looking through `fmt.Errorf` wrapping. An exception's location is a panic's first application frame, or else the code that reported it.
- Durations are measured in Go, so a slow request covers the whole pipeline, and a job's duration is `JobProcessed`'s. Transaction statements (begin, commit, savepoints) aren't slow queries.
- The Redis stream holds JSON in place of PHP's `serialize()`, so PHP and Go workers don't share a stream.
- CPU is read from `top` on macOS and `/proc/stat` on Linux; other systems need `DetectCPU` and `DetectMemory`.
- One-off commands don't flush Pulse's buffer when they end; call `pulse.From(ctx).Ingest(ctx)`.
- The migration runs on the default connection, while reads and writes use `PULSE_DB_CONNECTION`.
- Pulse drops errors from recording and ingesting, as PHP does, unless `HandleErrorsUsing` is set.

## Testing this package

```shell
go test ./...
```

The tests use SQLite in memory. To run them on PostgreSQL or MySQL, name a database in `PULSE_TEST_DATABASE_URL`, and they run in copies beside it, which they create and wipe:

```shell
PULSE_TEST_DATABASE_URL=postgres://postgres@127.0.0.1/pulse go test ./...
```

## License

MIT. The dashboard's stylesheet in `dist/` is Laravel Pulse's, MIT licensed; see [dist/LICENSE.md](dist/LICENSE.md).
