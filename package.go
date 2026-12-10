package pulse

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"net/http"
	"sync/atomic"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/auth"
	"go.laravel.com/config"
	"go.laravel.com/redis"
	"go.laravel.com/routing"
	"go.laravel.com/web"

	"github.com/reusserdesign/laravel-go-pulse/migrations"
)

//go:embed views
var views embed.FS

//go:embed dist
var dist embed.FS

// Package installs Pulse for the application's user type U, whose users the
// Application Usage card shows. U is any struct that auth.Session logs in.
type Package[U auth.Authenticatable] struct {
	configure    []func(cfg *Config)
	gate         func(r *web.Request, user *U) bool
	users        UserResolver
	ignoreRoutes bool
	ingest       func(storage Storage) Ingest

	current     atomic.Pointer[Pulse]
	cachePrefix atomic.Pointer[string]
}

// New returns the package. Each configure function changes the settings read
// from the environment.
func New[U auth.Authenticatable](configure ...func(cfg *Config)) *Package[U] {
	return &Package[U]{configure: configure}
}

// Gate decides who may view the dashboard, as PHP's viewPulse gate does.
// user is nil for guests. Until it's set, only the local environment may.
//
//	pulse.New[models.User]().Gate(func(r *web.Request, user *models.User) bool {
//		return user != nil && user.IsAdmin()
//	})
func (p *Package[U]) Gate(allow func(r *web.Request, user *U) bool) *Package[U] {
	p.gate = allow

	return p
}

// Users shows the Application Usage card's users through resolve, as PHP's
// Pulse::users does, in place of finding each with auth.ModelUsers and
// reading its Name, Email and Avatar fields.
func (p *Package[U]) Users(resolve UserResolver) *Package[U] {
	p.users = resolve

	return p
}

// IgnoreRoutes leaves the dashboard's route out, as PHP's
// Pulse::ignoreRoutes does, so the application can register
// [Package.Dashboard] itself behind [Package.Authorize] or middleware of its
// own.
func (p *Package[U]) IgnoreRoutes() *Package[U] {
	p.ignoreRoutes = true

	return p
}

// WithIngest replaces the ingest that PULSE_INGEST_DRIVER picks, as binding
// PHP's Ingest contract does. build receives the storage, for an ingest that
// writes to it.
func (p *Package[U]) WithIngest(build func(storage Storage) Ingest) *Package[U] {
	p.ingest = build

	return p
}

// Pulse returns the Pulse that the latest Register made, or nil before the
// application starts.
func (p *Package[U]) Pulse() *Pulse {
	return p.current.Load()
}

// Register installs the package:
//
//	GET /pulse   web, viewPulse: the dashboard, named pulse
//
// with the pulse:check, pulse:work, pulse:restart and pulse:clear commands,
// the migration of Pulse's tables, a tick that ingests once a second, the
// request recorders' global middleware, and listeners for jobs, beats and
// reported errors.
func (p *Package[U]) Register(app *laravel.Registrar) error {
	cfg := configFromEnv(app.Env())
	for _, change := range p.configure {
		change(&cfg)
	}
	appConfig := app.Config()

	compiled, err := compileRecorders(&cfg.Recorders, appConfig.App.BasePath)
	if err != nil {
		return err
	}
	if cfg.Storage.Driver != "database" {
		return fmt.Errorf("pulse: PULSE_STORAGE_DRIVER is set to %q, but only database storage is built in", cfg.Storage.Driver)
	}
	storage := NewDatabaseStorage(cfg.Storage)
	var ingest Ingest
	switch cfg.Ingest.Driver {
	case "storage":
		ingest = StorageIngest{Storage: storage}
	case "redis":
		name := cfg.Ingest.RedisConnection
		ingest = RedisIngest{
			Keep:  cfg.Ingest.Keep,
			Chunk: cfg.Ingest.RedisChunk,
			Client: func(ctx context.Context) Stream {
				if name == "" {
					return redis.From(ctx)
				}

				return redis.Connection(ctx, name)
			},
		}
	case "null":
		ingest = NullIngest{}
	default:
		if p.ingest == nil {
			return fmt.Errorf("pulse: PULSE_INGEST_DRIVER is set to %q, which isn't storage, redis or null", cfg.Ingest.Driver)
		}
	}
	if p.ingest != nil {
		ingest = p.ingest(storage)
	}

	users := p.users
	if users == nil {
		users = modelUsers[U]
	}
	pulse := &Pulse{config: cfg, recorders: compiled, storage: storage, ingest: ingest, users: users}
	pulse.recording.Store(cfg.Enabled)
	prefix := appConfig.Cache.Prefix
	p.cachePrefix.Store(&prefix)
	p.current.Store(pulse)

	app.Services(pulse)
	app.Migrations(migrations.All...)
	app.Commands(&Check{}, &Work{}, &Restart{}, &Clear{})
	app.Ticks(laravel.Tick{Name: "pulse:ingest", Every: time.Second, RunOnShutdown: true, Run: pulse.tick})

	if cfg.Enabled {
		app.Middleware(func(m *laravel.Middleware) {
			m.Global.Prepend(RecordRequests{pulse: p.current.Load})
		})
		app.Errors(web.Errors{Report: pulse.recordException})
		app.Listeners(
			laravel.Listen(pulse.recordJob),
			laravel.Listen(pulse.recordServer),
			laravel.Listen(func(ctx context.Context, e ExceptionReported) error {
				pulse.recordException(ctx, e.Err)

				return nil
			}),
		)
	}

	viewFiles, err := fs.Sub(views, "views")
	if err != nil {
		return err
	}
	app.Views("pulse", viewFiles)
	assets, err := fs.Sub(dist, "dist")
	if err != nil {
		return err
	}
	app.Assets("pulse", assets)

	if !p.ignoreRoutes {
		app.Web(func(route *routing.Router, _ *config.Config) {
			group := route
			if cfg.Domain != "" {
				group = route.Domain(cfg.Domain)
			}
			group.Get("/"+cfg.Path, p.Dashboard).Middleware(p.Authorize()).Name("pulse")
		})
	}

	return nil
}

// cacheKeyPrefix returns the application's cache prefix, which the
// CacheInteractions recorder leaves out of keys.
func (p *Package[U]) cacheKeyPrefix() string {
	if prefix := p.cachePrefix.Load(); prefix != nil {
		return *prefix
	}

	return ""
}

// Authorize returns the middleware that lets only those [Package.Gate]
// allows see the dashboard, as PHP's Authorize middleware does.
func (p *Package[U]) Authorize() web.Middleware {
	return authorize(func(r *web.Request) bool {
		if p.gate == nil {
			return config.From(r).App.Env == config.Local
		}
		var user *U
		if auth.ID(r) != "" {
			user = auth.User[U](r)
		}

		return p.gate(r, user)
	})
}

type authorize func(r *web.Request) bool

// Handle answers 403 Forbidden unless the gate allows the request.
func (allow authorize) Handle(r *web.Request, next web.Next) *web.Response {
	if !allow(r) {
		return web.Abort(http.StatusForbidden)
	}

	return next(r)
}

// Dashboard answers GET /pulse with the dashboard. See [Package.Register].
func (p *Package[U]) Dashboard(r *web.Request) *web.Response {
	pulse := From(r)
	data, err := pulse.dashboard(r)
	if err != nil {
		return web.Fail(err)
	}
	res := web.View("pulse::dashboard", data)
	if r.Header.Get("X-Pulse-Cards") != "" {
		res = res.Fragment("cards")
	}

	return res
}

var _ laravel.Package = (*Package[auth.Authenticatable])(nil)
