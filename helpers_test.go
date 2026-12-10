package pulse_test

import (
	"cmp"
	"context"
	"errors"
	"os"
	"strconv"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/auth"
	"go.laravel.com/cache"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/db/mysql"
	"go.laravel.com/db/postgres"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/laraveltest"
	"go.laravel.com/model"
	"go.laravel.com/routing"
	"go.laravel.com/schema"
	"go.laravel.com/web"

	pulse "github.com/reusserdesign/laravel-go-pulse"
)

type User struct {
	ID            int64     `json:"id"`
	Name          string    `json:"name"`
	Email         string    `json:"email"`
	Password      *string   `json:"-"`
	RememberToken *string   `json:"-"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

func (u User) AuthIdentifier() string {
	return strconv.FormatInt(u.ID, 10)
}

func (u User) AuthPassword() string {
	if u.Password == nil {
		return ""
	}

	return *u.Password
}

func (u User) AuthRememberToken() string {
	if u.RememberToken == nil {
		return ""
	}

	return *u.RememberToken
}

func createUsersTable(ctx context.Context) error {
	return schema.Create(ctx, "users", func(table *schema.Blueprint) {
		table.ID()
		table.String("name")
		table.String("email").Unique()
		table.String("password").Nullable()
		table.RememberToken()
		table.Timestamps()
	})
}

// now is the time tests freeze the clock at: on a minute that starts a
// bucket of every period.
var now = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

// newApp builds a host application with Pulse installed, its clock frozen at
// now. PULSE_TEST_DATABASE_URL runs the tests on another database, such as a
// Postgres or MySQL database kept for them, which they wipe.
func newApp(t testing.TB, pkg *pulse.Package[User], with ...laraveltest.Option) *laraveltest.Client {
	t.Helper()
	if pkg == nil {
		pkg = pulse.New[User]()
	}

	with = append([]laraveltest.Option{
		laraveltest.Env(map[string]string{"DATABASE_URL": cmp.Or(os.Getenv("PULSE_TEST_DATABASE_URL"), "sqlite::memory:")}),
		laraveltest.RefreshDatabase,
	}, with...)

	client := laraveltest.New(t, laravel.Options{
		Drivers:       []db.Driver{sqlite.Driver, postgres.Driver, mysql.Driver},
		Packages:      []laravel.Package{pkg},
		QueryListener: pkg.QueryListener,
		HTTP:          pkg.HTTP,
		Cache:         pkg.CacheStore(cache.NewMemoryStore()),
		Migrations:    []db.Migration{{Name: "0001_01_01_000000_create_users_table", Run: createUsersTable}},
		Middleware: func(m *laravel.Middleware, _ *config.Config) {
			m.Web.Append(auth.Session[User]{})
		},
		Routes: laravel.Routes{
			Web: func(route *routing.Router, _ *config.Config) {
				route.Get("/users/{user}", showUser).Name("users.show")
				route.Get("/fail", func(*web.Request) *web.Response { return web.Fail(errBroken) })
				route.Get("/panic", func(*web.Request) *web.Response { panic("the handler broke") })
			},
			API: func(route *routing.Router, _ *config.Config) {
				route.Middleware(pulse.RememberUserMiddleware{ID: func(r *web.Request) string { return r.Header.Get("X-User") }}).
					Get("/token", func(*web.Request) *web.Response { return web.Text("ok") })
			},
		},
	}, with...)
	client.TravelTo(now)

	return client
}

var errBroken = errors.New("the database is unreachable")

func showUser(r *web.Request) *web.Response {
	return web.Text("user " + r.PathValue("user"))
}

// admin lets every signed-in user view the dashboard.
func admin(pkg *pulse.Package[User]) *pulse.Package[User] {
	return pkg.Gate(func(_ *web.Request, user *User) bool { return user != nil })
}

func createUser(t testing.TB, client *laraveltest.Client, name, email string) *User {
	t.Helper()
	user := User{Name: name, Email: email}
	if err := model.Create(client.Context(), &user); err != nil {
		t.Fatal(err)
	}

	return &user
}

// ingest flushes Pulse's buffer to storage.
func ingest(t testing.TB, client *laraveltest.Client) int {
	t.Helper()
	n, err := pulse.From(client.Context()).Ingest(client.Context())
	if err != nil {
		t.Fatal(err)
	}

	return n
}

// countRows counts a table's rows of typ, or all of them.
func countRows(t testing.TB, client *laraveltest.Client, table, typ string) int {
	t.Helper()
	query := db.Table(table)
	if typ != "" {
		query = query.Where("type", "=", typ)
	}
	n, err := query.Count(client.Context())
	if err != nil {
		t.Fatal(err)
	}

	return n
}

type aggregateRow struct {
	Bucket    int64   `db:"bucket"`
	Period    int64   `db:"period"`
	Type      string  `db:"type"`
	Key       string  `db:"key"`
	Aggregate string  `db:"aggregate"`
	Value     float64 `db:"value"`
	Count     *int64  `db:"count"`
}

func aggregates(t testing.TB, client *laraveltest.Client, typ, aggregate string, period int64) []aggregateRow {
	t.Helper()
	rows, err := db.Table("pulse_aggregates").
		Select("bucket", "period", "type", "key", "aggregate", "value", "count").
		Where("type", "=", typ).Where("aggregate", "=", aggregate).Where("period", "=", period).
		OrderBy("bucket").OrderBy("key").
		Get[aggregateRow](client.Context())
	if err != nil {
		t.Fatal(err)
	}

	return rows
}

func ptr[T any](v T) *T { return &v }

func value(v *float64) float64 {
	if v == nil {
		return -1
	}

	return *v
}
