package pulse

import (
	"cmp"
	"errors"
	"os"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/config"
)

// Config is Pulse's settings, after config/pulse.php. Register reads them
// from the environment, with the same variables and defaults as PHP, then
// hands them to each function given to [New]:
//
//	pulse.New[models.User](func(cfg *pulse.Config) {
//		cfg.Recorders.SlowRequests.Ignore = append(cfg.Recorders.SlowRequests.Ignore, "#^/health#")
//		cfg.Recorders.SlowJobs.Threshold.Patterns = []pulse.PatternThreshold{{Pattern: `/^App\\Jobs\\Import/`, Milliseconds: 30_000}}
//	})
//
// Patterns are PHP regular expressions with their delimiters, such as
// "#^/api#" or "/^illuminate:/i", and use Go's RE2 syntax inside them, which
// has no backreferences.
type Config struct {
	// Enabled is PULSE_ENABLED. When false, Pulse records nothing, though the
	// dashboard still shows what's stored.
	Enabled bool
	// Domain is PULSE_DOMAIN, the host the dashboard answers on, or "" for
	// any.
	Domain string
	// Path is PULSE_PATH, where the dashboard lives: pulse unless set.
	Path string

	Storage StorageConfig
	Ingest  IngestConfig

	// Cache is PULSE_CACHE_DRIVER, the cache store that pulse:check's
	// throttling and lock and the restart signal use, or "" for the default
	// store.
	Cache string

	Recorders RecordersConfig
}

// StorageConfig is where Pulse keeps its data.
type StorageConfig struct {
	// Driver is PULSE_STORAGE_DRIVER. Only database is built in.
	Driver string
	// Keep is PULSE_STORAGE_KEEP: how long stored data is kept, at most
	// seven days. "7 days" unless set.
	Keep time.Duration
	// Connection is PULSE_DB_CONNECTION, the database connection Pulse reads
	// and writes, or "" for the default one.
	Connection string
	// Chunk is how many rows each insert writes.
	Chunk int
}

// IngestConfig is how recorded entries reach storage.
type IngestConfig struct {
	// Driver is PULSE_INGEST_DRIVER: storage writes entries straight to
	// storage, redis adds them to a Redis stream that pulse:work moves to
	// storage, and null drops them.
	Driver string
	// Buffer is PULSE_INGEST_BUFFER: once more entries than this are
	// waiting, Pulse ingests them without waiting for the next flush.
	Buffer int
	// TrimLottery is the odds, as wins out of chances, that an ingest also
	// trims old data: 1 in 1,000.
	TrimLottery [2]int
	// Keep is PULSE_INGEST_KEEP: how long the Redis stream keeps items,
	// "7 days" unless set. A whole number keeps that many items.
	Keep string
	// RedisConnection is PULSE_REDIS_CONNECTION, the Redis connection of the
	// stream, or "" for the default one.
	RedisConnection string
	// RedisChunk is how many stream items pulse:work stores at once.
	RedisChunk int
}

// RecordersConfig is each recorder's settings, as config/pulse.php's
// recorders array holds them.
type RecordersConfig struct {
	CacheInteractions    CacheInteractionsConfig
	Exceptions           ExceptionsConfig
	Queues               QueuesConfig
	Servers              ServersConfig
	SlowJobs             SlowJobsConfig
	SlowOutgoingRequests SlowOutgoingRequestsConfig
	SlowQueries          SlowQueriesConfig
	SlowRequests         SlowRequestsConfig
	UserJobs             UserJobsConfig
	UserRequests         UserRequestsConfig
}

// Sampling is the settings every recorder of events shares.
type Sampling struct {
	// Enabled turns the recorder on.
	Enabled bool
	// SampleRate is the share of events recorded, from 0 to 1. The dashboard
	// scales sampled counts back up.
	SampleRate float64
	// Ignore lists patterns of what not to record.
	Ignore []string
}

// Threshold is how slow something must be, in milliseconds, before Pulse
// records it. The first of Patterns that matches decides; otherwise Default
// does.
type Threshold struct {
	Default  int
	Patterns []PatternThreshold
}

// PatternThreshold is the threshold of what Pattern matches, as a PHP
// threshold array's pattern keys give it.
type PatternThreshold struct {
	Pattern      string
	Milliseconds int
}

// Group renames what Pattern matches to Replacement before recording, so
// keys such as URLs with IDs in them are counted together. Replacement may
// refer to the pattern's groups as \1 or $1.
type Group struct {
	Pattern     string
	Replacement string
}

// CacheInteractionsConfig is the CacheInteractions recorder, set with
// PULSE_CACHE_INTERACTIONS_ENABLED and PULSE_CACHE_INTERACTIONS_SAMPLE_RATE.
type CacheInteractionsConfig struct {
	Sampling
	Groups []Group
}

// ExceptionsConfig is the Exceptions recorder, set with
// PULSE_EXCEPTIONS_ENABLED, PULSE_EXCEPTIONS_SAMPLE_RATE and
// PULSE_EXCEPTIONS_LOCATION. Ignore matches the error's type.
type ExceptionsConfig struct {
	Sampling
	// Location records where each error happened.
	Location bool
}

// QueuesConfig is the Queues recorder, set with PULSE_QUEUES_ENABLED and
// PULSE_QUEUES_SAMPLE_RATE. Ignore matches the job's name.
type QueuesConfig struct {
	Sampling
}

// ServersConfig is the Servers recorder that pulse:check runs.
type ServersConfig struct {
	// ServerName is PULSE_SERVER_NAME, the host name unless set.
	ServerName string
	// Directories are PULSE_SERVER_DIRECTORIES, separated by colons: / unless
	// set.
	Directories []string
	// DetectCPU replaces how the CPU's usage, in percent, is read, as PHP's
	// Servers::detectCpuUsing does.
	DetectCPU func() (int, error)
	// DetectMemory replaces how memory is read, in megabytes, as PHP's
	// Servers::detectMemoryUsing does.
	DetectMemory func() (total, used int, err error)
}

// SlowJobsConfig is the SlowJobs recorder, set with PULSE_SLOW_JOBS_ENABLED,
// PULSE_SLOW_JOBS_SAMPLE_RATE and PULSE_SLOW_JOBS_THRESHOLD. Ignore and the
// threshold's patterns match the job's name.
type SlowJobsConfig struct {
	Sampling
	Threshold Threshold
}

// SlowOutgoingRequestsConfig is the SlowOutgoingRequests recorder, set with
// PULSE_SLOW_OUTGOING_REQUESTS_ENABLED, _SAMPLE_RATE and _THRESHOLD. Ignore,
// groups and the threshold's patterns match the URL.
type SlowOutgoingRequestsConfig struct {
	Sampling
	Threshold Threshold
	Groups    []Group
}

// SlowQueriesConfig is the SlowQueries recorder, set with
// PULSE_SLOW_QUERIES_ENABLED, _SAMPLE_RATE, _THRESHOLD, _LOCATION and
// _MAX_QUERY_LENGTH. Ignore and the threshold's patterns match the SQL.
type SlowQueriesConfig struct {
	Sampling
	Threshold Threshold
	// Location records the code that ran each query.
	Location bool
	// MaxQueryLength shortens longer SQL, or 0 to keep it whole.
	MaxQueryLength int
}

// SlowRequestsConfig is the SlowRequests recorder, set with
// PULSE_SLOW_REQUESTS_ENABLED, _SAMPLE_RATE and _THRESHOLD. Ignore and the
// threshold's patterns match the route's path.
type SlowRequestsConfig struct {
	Sampling
	Threshold Threshold
}

// UserJobsConfig is the UserJobs recorder, set with PULSE_USER_JOBS_ENABLED
// and PULSE_USER_JOBS_SAMPLE_RATE.
type UserJobsConfig struct {
	Sampling
}

// UserRequestsConfig is the UserRequests recorder, set with
// PULSE_USER_REQUESTS_ENABLED and PULSE_USER_REQUESTS_SAMPLE_RATE. Ignore
// matches the route's path.
type UserRequestsConfig struct {
	Sampling
}

// DefaultVendorCacheKeys are the cache keys of Laravel and its packages,
// which the CacheInteractions recorder ignores unless changed, as PHP's
// Pulse::defaultVendorCacheKeys.
func DefaultVendorCacheKeys() []string {
	return []string{
		`/(^laravel_vapor_job_attemp(t?)s:)/`,                            // Laravel Vapor keys...
		`/^.+@.+\|(?:(?:\d+\.\d+\.\d+\.\d+)|[0-9a-fA-F:]+)(?::timer)?$/`, // Breeze / Jetstream keys...
		`/^[a-zA-Z0-9]{40}$/`,                                            // Session IDs...
		`/^illuminate:/`,                                                 // Laravel keys...
		`/^laravel:pulse:/`,                                              // Pulse keys...
		`/^laravel:reverb:/`,                                             // Reverb keys...
		`/^nova/`,                                                        // Nova keys...
		`/^telescope:/`,                                                  // Telescope keys...
	}
}

func configFromEnv(env *config.Env) Config {
	path := strings.Trim(env.String("PULSE_PATH", "pulse"), "/")
	host, _ := os.Hostname()
	keep := env.Value("PULSE_STORAGE_KEEP", 7*24*time.Hour, parseInterval)
	dashboard := []string{"#^/" + escapeDelimiter(path, '#') + "$#", "#^/telescope#"}

	sampling := func(prefix string, ignore ...string) Sampling {
		return Sampling{
			Enabled:    env.Bool(prefix+"_ENABLED", true),
			SampleRate: env.Value(prefix+"_SAMPLE_RATE", 1.0, parseRate),
			Ignore:     ignore,
		}
	}
	threshold := func(prefix string) Threshold {
		return Threshold{Default: env.Int(prefix+"_THRESHOLD", 1000)}
	}

	return Config{
		Enabled: env.Bool("PULSE_ENABLED", true),
		Domain:  env.String("PULSE_DOMAIN", ""),
		Path:    path,
		Storage: StorageConfig{
			Driver:     env.String("PULSE_STORAGE_DRIVER", "database"),
			Keep:       keep,
			Connection: env.String("PULSE_DB_CONNECTION", ""),
			Chunk:      1000,
		},
		Ingest: IngestConfig{
			Driver:          env.String("PULSE_INGEST_DRIVER", "storage"),
			Buffer:          env.Int("PULSE_INGEST_BUFFER", 5000),
			TrimLottery:     [2]int{1, 1000},
			Keep:            env.String("PULSE_INGEST_KEEP", "7 days"),
			RedisConnection: env.String("PULSE_REDIS_CONNECTION", ""),
			RedisChunk:      1000,
		},
		Cache: env.String("PULSE_CACHE_DRIVER", ""),
		Recorders: RecordersConfig{
			CacheInteractions: CacheInteractionsConfig{
				Sampling: sampling("PULSE_CACHE_INTERACTIONS", DefaultVendorCacheKeys()...),
				Groups:   []Group{{Pattern: `/^job-exceptions:.*/`, Replacement: "job-exceptions:*"}},
			},
			Exceptions: ExceptionsConfig{
				Sampling: sampling("PULSE_EXCEPTIONS"),
				Location: env.Bool("PULSE_EXCEPTIONS_LOCATION", true),
			},
			Queues: QueuesConfig{Sampling: sampling("PULSE_QUEUES")},
			Servers: ServersConfig{
				ServerName:  env.String("PULSE_SERVER_NAME", host),
				Directories: strings.Split(env.String("PULSE_SERVER_DIRECTORIES", "/"), ":"),
			},
			SlowJobs: SlowJobsConfig{
				Sampling:  sampling("PULSE_SLOW_JOBS"),
				Threshold: threshold("PULSE_SLOW_JOBS"),
			},
			SlowOutgoingRequests: SlowOutgoingRequestsConfig{
				Sampling:  sampling("PULSE_SLOW_OUTGOING_REQUESTS"),
				Threshold: threshold("PULSE_SLOW_OUTGOING_REQUESTS"),
			},
			SlowQueries: SlowQueriesConfig{
				// PHP's patterns use a backreference to match either quote,
				// which RE2 lacks, so each quote has its own alternative.
				Sampling: sampling("PULSE_SLOW_QUERIES",
					"/(?:\"pulse_[\\w]+?\"|`pulse_[\\w]+?`)/",         // Pulse tables...
					"/(?:\"telescope_[\\w]+?\"|`telescope_[\\w]+?`)/", // Telescope tables...
				),
				Threshold:      threshold("PULSE_SLOW_QUERIES"),
				Location:       env.Bool("PULSE_SLOW_QUERIES_LOCATION", true),
				MaxQueryLength: env.Int("PULSE_SLOW_QUERIES_MAX_QUERY_LENGTH", 0),
			},
			SlowRequests: SlowRequestsConfig{
				Sampling:  sampling("PULSE_SLOW_REQUESTS", dashboard...),
				Threshold: threshold("PULSE_SLOW_REQUESTS"),
			},
			UserJobs:     UserJobsConfig{Sampling: sampling("PULSE_USER_JOBS")},
			UserRequests: UserRequestsConfig{Sampling: sampling("PULSE_USER_REQUESTS", dashboard...)},
		},
	}
}

// parseRate reads a sample rate from 0 to 1.
func parseRate(text string) (float64, error) {
	rate, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
	if err != nil || rate < 0 || rate > 1 {
		return 0, errors.New("isn't a sample rate from 0 to 1")
	}

	return rate, nil
}

// parseInterval reads an interval as CarbonInterval::fromString does, such
// as "7 days", "12 hours 30 minutes" or "90m", or else as a Go duration.
func parseInterval(text string) (time.Duration, error) {
	text = strings.TrimSpace(text)
	if d, err := time.ParseDuration(text); err == nil {
		return d, nil
	}
	units := map[string]time.Duration{
		"s": time.Second, "sec": time.Second, "secs": time.Second, "second": time.Second, "seconds": time.Second,
		"m": time.Minute, "min": time.Minute, "mins": time.Minute, "minute": time.Minute, "minutes": time.Minute,
		"h": time.Hour, "hour": time.Hour, "hours": time.Hour,
		"d": 24 * time.Hour, "day": 24 * time.Hour, "days": 24 * time.Hour,
		"w": 7 * 24 * time.Hour, "week": 7 * 24 * time.Hour, "weeks": 7 * 24 * time.Hour,
	}
	fields := strings.Fields(strings.ToLower(text))
	if len(fields) == 0 {
		return 0, errors.New("isn't an interval such as 7 days")
	}
	var total time.Duration
	for i := 0; i < len(fields); i++ {
		number, unit := fields[i], ""
		if j := strings.IndexFunc(number, func(r rune) bool { return (r < '0' || r > '9') && r != '.' }); j > 0 {
			number, unit = number[:j], number[j:]
		} else if i+1 < len(fields) {
			i++
			unit = fields[i]
		}
		amount, err := strconv.ParseFloat(number, 64)
		size, ok := units[cmp.Or(unit, "?")]
		if err != nil || !ok {
			return 0, errors.New("isn't an interval such as 7 days")
		}
		total += time.Duration(amount * float64(size))
	}

	return total, nil
}

// escapeDelimiter escapes delimiter in text, for a pattern built from it.
func escapeDelimiter(text string, delimiter byte) string {
	return strings.ReplaceAll(text, string(delimiter), `\`+string(delimiter))
}
