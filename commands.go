package pulse

import (
	"context"
	"errors"
	"flag"
	"os"
	"strings"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/console"
	"go.laravel.com/date"
	"go.laravel.com/event"
	"go.laravel.com/str"
)

// restartKey is the cache key of the restart signal, as in PHP.
const restartKey = "laravel:pulse:restart"

// lastRestart reads the restart signal, or 0 when there's none.
func (p *Pulse) lastRestart(ctx context.Context) int64 {
	restart, _, err := p.cache(ctx).Get[int64](ctx, restartKey)
	if err != nil {
		p.rescue(err)
	}

	return restart
}

// Check is pulse:check: it takes a snapshot of the server's pulse every
// second, dispatching [SharedBeat] on every server and [IsolatedBeat] on one,
// until pulse:restart.
type Check struct {
	once bool
}

// Name returns pulse:check.
func (*Check) Name() string { return "pulse:check" }

// Description describes the command.
func (*Check) Description() string { return "Take a snapshot of the current server's pulse" }

// Flags declares --once.
func (c *Check) Flags(f *flag.FlagSet) {
	f.BoolVar(&c.once, "once", false, "Take a single snapshot")
}

// LongRunning keeps the command out of a single trace span.
func (*Check) LongRunning() bool { return true }

// Run beats until pulse:restart, or once with --once.
func (c *Check) Run(ctx context.Context, _ *console.Console) error {
	pulse := From(ctx)
	vapor := os.Getenv("VAPOR_SSM_PATH") != ""
	instance := str.Random(16)
	if vapor {
		instance = "vapor"
	}
	lastRestart := pulse.lastRestart(ctx)
	lock := pulse.cache(ctx).Lock("laravel:pulse:check", time.Second)

	for {
		if pulse.lastRestart(ctx) != lastRestart {
			return nil
		}
		now := date.Now(ctx)
		if won, err := lock.Acquire(ctx); err == nil && won {
			pulse.rescue(event.Dispatch(ctx, IsolatedBeat{Time: now}))
		}
		pulse.rescue(event.Dispatch(ctx, SharedBeat{Time: now, Instance: instance}))
		if _, err := pulse.Ingest(ctx); err != nil {
			pulse.rescue(err)
		}
		if vapor || c.once {
			return nil
		}
		if !sleep(ctx, time.Until(time.Now().Truncate(time.Second).Add(time.Second))) {
			return nil
		}
	}
}

// Work is pulse:work: it moves the Redis stream's items to storage every
// second, and trims storage every ten minutes, until pulse:restart.
type Work struct {
	stopWhenEmpty bool
}

// Name returns pulse:work.
func (*Work) Name() string { return "pulse:work" }

// Description describes the command.
func (*Work) Description() string { return "Process incoming Pulse data from the ingest stream" }

// Flags declares --stop-when-empty.
func (w *Work) Flags(f *flag.FlagSet) {
	f.BoolVar(&w.stopWhenEmpty, "stop-when-empty", false, "Stop when the stream is empty")
}

// LongRunning keeps the command out of a single trace span.
func (*Work) LongRunning() bool { return true }

// Run digests until pulse:restart, or once with --stop-when-empty.
func (w *Work) Run(ctx context.Context, _ *console.Console) error {
	pulse := From(ctx)
	lastRestart := pulse.lastRestart(ctx)
	lastTrimmed := date.Now(ctx).Truncate(time.Minute)

	for {
		now := date.Now(ctx)
		if pulse.lastRestart(ctx) != lastRestart {
			return nil
		}
		if _, err := pulse.Digest(ctx); err != nil {
			pulse.rescue(err)
		}
		if now.Add(-10 * time.Minute).After(lastTrimmed) {
			pulse.rescue(pulse.Trim(ctx))
			lastTrimmed = now
		}
		if w.stopWhenEmpty {
			return nil
		}
		if !sleep(ctx, time.Second) {
			return nil
		}
	}
}

// Restart is pulse:restart: it signals running pulse:check and pulse:work
// commands to stop after their current beat, so a process monitor restarts
// them with new code.
type Restart struct{}

// Name returns pulse:restart.
func (*Restart) Name() string { return "pulse:restart" }

// Description describes the command.
func (*Restart) Description() string { return `Restart any running "work" and "check" commands` }

// Run broadcasts the restart signal.
func (*Restart) Run(ctx context.Context, c *console.Console) error {
	pulse := From(ctx)
	// The cache has no "forever"; a signal outlives any process.
	if err := pulse.cache(ctx).Put(ctx, restartKey, date.Now(ctx).Unix(), 5*365*24*time.Hour); err != nil {
		return err
	}
	c.Info("Broadcasting pulse restart signal.")

	return nil
}

// Clear is pulse:clear, or pulse:purge: it deletes all of Pulse's data, or
// only that of the --type options.
type Clear struct {
	types stringList
	force bool
}

type stringList []string

func (l *stringList) String() string { return strings.Join(*l, ",") }

func (l *stringList) Set(value string) error {
	*l = append(*l, value)

	return nil
}

// Name returns pulse:clear.
func (*Clear) Name() string { return "pulse:clear" }

// Aliases returns pulse:purge.
func (*Clear) Aliases() []string { return []string{"pulse:purge"} }

// Description describes the command.
func (*Clear) Description() string { return "Delete all Pulse data from storage" }

// Flags declares --type, which may repeat, and --force.
func (c *Clear) Flags(f *flag.FlagSet) {
	f.Var(&c.types, "type", "Only clear the specified type(s)")
	f.BoolVar(&c.force, "force", false, "Force the operation to run when in production")
}

// errCancelled is returned when the confirmation in production is declined.
var errCancelled = errors.New("pulse: the command was cancelled")

// Run purges, asking first in production unless --force.
func (c *Clear) Run(ctx context.Context, out *console.Console) error {
	if config.From(ctx).App.Env == config.Production && !c.force {
		confirmed, err := out.Confirm(ctx, "Are you sure you want to run this command?", false)
		if err != nil {
			return err
		}
		if !confirmed {
			out.Warn("Command cancelled.")

			return errCancelled
		}
	}
	pulse := From(ctx)
	if len(c.types) > 0 {
		out.Infof("Purging Pulse data for [%s]", strings.Join(c.types, ", "))

		return pulse.Purge(ctx, c.types...)
	}
	out.Info("Purging all Pulse data")

	return pulse.Purge(ctx)
}
