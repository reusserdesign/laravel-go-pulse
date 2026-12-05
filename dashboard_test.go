package pulse_test

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/laraveltest"
	"go.laravel.com/routing"
	"go.laravel.com/vite"
	"go.laravel.com/web"

	pulse "github.com/reusserdesign/laravel-go-pulse"
)

func TestTheDashboardIsOnlyLocalUntilTheGateIsSet(t *testing.T) {
	newApp(t, nil).Get("/pulse").AssertForbidden()
	newApp(t, nil, laraveltest.Env(map[string]string{"APP_ENV": "local"})).Get("/pulse").AssertOK().AssertSee("Laravel")
}

func TestTheGateDecidesWhoSeesTheDashboard(t *testing.T) {
	client := newApp(t, admin(pulse.New[User]()))
	client.Get("/pulse").AssertForbidden()
	user := createUser(t, client, "Taylor", "taylor@example.com")
	client.ActingAs(user).Get("/pulse").AssertOK().AssertViewIs("pulse::dashboard")
}

func TestTheDashboardIsNamedAndMovable(t *testing.T) {
	client := newApp(t, admin(pulse.New[User]()), laraveltest.Env(map[string]string{"PULSE_PATH": "admin/pulse"}))
	user := createUser(t, client, "Taylor", "taylor@example.com")
	client.ActingAs(user).Get("/admin/pulse").AssertOK()
	client.ActingAs(user).Get("/pulse").AssertNotFound()
}

func TestTheDashboardShowsEachCard(t *testing.T) {
	pkg := admin(pulse.New[User](func(cfg *pulse.Config) {
		cfg.Recorders.SlowJobs.Threshold.Patterns = []pulse.PatternThreshold{{Pattern: "/Import/", Milliseconds: 5000}}
	}))
	client := newApp(t, pkg, laraveltest.Env(map[string]string{"PULSE_SLOW_REQUESTS_SAMPLE_RATE": "0.5"}))
	user := createUser(t, client, "Taylor Otwell", "taylor@example.com")
	ctx := client.Context()
	record(client, pulse.NewEntry("slow_request", `["GET","\/orders\/{order}","app\/handlers\/orders.Show"]`).WithValue(1234).Max().Count())
	record(client, pulse.NewEntry("slow_query", `["select * from orders","app\/orders.go:12"]`).WithValue(2500).Max().Count())
	record(client, pulse.NewEntry("slow_job", "ImportOrders").WithValue(6000).Max().Count())
	record(client, pulse.NewEntry("slow_outgoing_request", `["POST","https:\/\/api.stripe.com\/v1\/charges"]`).WithValue(1500).Max().Count())
	record(client, pulse.NewEntry("exception", `["*fs.PathError","app\/files.go:9"]`).WithValue(now.Unix()-120).Max().Count())
	record(client, pulse.NewEntry("cache_hit", "orders:*").Count())
	record(client, pulse.NewEntry("cache_hit", "orders:*").Count())
	record(client, pulse.NewEntry("cache_miss", "orders:*").Count())
	record(client, pulse.NewEntry("user_request", strconv.FormatInt(user.ID, 10)).Count())
	record(client, pulse.NewEntry("user_request", "404").Count())
	record(client, pulse.NewEntry("processed", "database:emails").Count().OnlyBuckets())
	record(client, pulse.NewEntry("cpu", "web-1").WithValue(42).Avg().OnlyBuckets())
	record(client, pulse.NewEntry("memory", "web-1").WithValue(2048).Avg().OnlyBuckets())
	pulse.Set(ctx, pulse.NewValue("system", "web-1", `{"name":"web-1","cpu":42,"memory_used":2048,"memory_total":8192,"storage":[{"directory":"/","total":512000,"used":128000}]}`))
	ingest(t, client)

	res := client.ActingAs(user).Get("/pulse").AssertOK()
	for _, want := range []string{
		"/orders/{order}", "app/handlers/orders.Show", "1,234",
		"select * from orders", "app/orders.go:12", "2,500",
		"ImportOrders", "5000ms threshold",
		"https://api.stripe.com/v1/charges",
		"*fs.PathError", "2 minutes ago",
		"orders:*", "66.67%",
		"Taylor Otwell", "taylor@example.com", "ID: 404",
		"Top 10 Users Making Requests",
		"emails",
		"web-1", "42%", "2.0GB", "8.0GB", "125GB", "500GB",
		"1000ms threshold, past hour",
		"~2",
	} {
		res.AssertSee(want)
	}
}

func TestTheDashboardKeepsThePeriodAndSortInTheQuery(t *testing.T) {
	client := newApp(t, admin(pulse.New[User]()))
	user := createUser(t, client, "Taylor", "taylor@example.com")
	record(client, pulse.NewEntry("slow_request", `["GET","\/fast","h"]`).WithValue(1000).At(now.Add(-2*time.Hour)).Max().Count())
	for range 3 {
		record(client, pulse.NewEntry("slow_request", `["GET","\/often","h"]`).WithValue(1100).Max().Count())
	}
	record(client, pulse.NewEntry("slow_request", `["GET","\/slowest","h"]`).WithValue(9000).Max().Count())
	ingest(t, client)

	page := client.ActingAs(user).Get("/pulse").AssertOK().AssertDontSee("/fast").Body
	if strings.Index(page, "/slowest") > strings.Index(page, "/often") {
		t.Error("the slowest request isn't first")
	}
	page = client.ActingAs(user).Get("/pulse?period=6_hours&slow-requests=count").AssertOK().AssertSee("/fast").AssertSee("past 6 hours").Body
	if strings.Index(page, "/often") > strings.Index(page, "/slowest") {
		t.Error("sorting by count didn't put the most frequent request first")
	}
	if !strings.Contains(page, `name="period" value="6_hours"`) {
		t.Error("the sort forms don't keep the period")
	}
}

func TestTheDashboardRefreshesOnlyItsCards(t *testing.T) {
	client := newApp(t, admin(pulse.New[User]()))
	user := createUser(t, client, "Taylor", "taylor@example.com")
	body := client.ActingAs(user).WithHeader("X-Pulse-Cards", "1").Get("/pulse").AssertOK().Body
	if strings.Contains(body, "<html") || !strings.Contains(body, `id="pulse-cards"`) {
		t.Errorf("got %s", body)
	}
}

func TestTheDashboardsAssetsAreServed(t *testing.T) {
	newApp(t, nil).Get("/vendor/pulse/pulse.css").AssertOK()
}

func TestTheRoutesCanBeLeftOut(t *testing.T) {
	pkg := pulse.New[User]().IgnoreRoutes()
	client := newApp(t, pkg, laraveltest.OptionFunc(func(_ testing.TB, o *laravel.Options) {
		o.Routes.Bare = func(route *routing.Router, _ *config.Config) {
			route.Middleware(pkg.Authorize()).Get("/monitor", pkg.Dashboard)
		}
	}))
	client.Get("/pulse").AssertNotFound()
	client.Get("/monitor").AssertForbidden()
}

func TestUsersCanBeShownYourOwnWay(t *testing.T) {
	pkg := admin(pulse.New[User]()).Users(func(_ context.Context, ids []string) (map[string]pulse.User, error) {
		users := map[string]pulse.User{}
		for _, id := range ids {
			users[id] = pulse.User{Name: "Customer " + id, Extra: "VIP", Avatar: "https://example.com/" + id + ".png"}
		}

		return users, nil
	})
	client := newApp(t, pkg)
	user := createUser(t, client, "Taylor", "taylor@example.com")
	record(client, pulse.NewEntry("user_job", "7").Count())
	ingest(t, client)

	client.ActingAs(user).Get("/pulse?usage=jobs").AssertOK().
		AssertSee("Top 10 Users Dispatching Jobs").AssertSee("Customer 7").AssertSee("https://example.com/7.png")
}

func TestTheDashboardCarriesTheCSPNonce(t *testing.T) {
	client := newApp(t, admin(pulse.New[User]()), laraveltest.OptionFunc(func(_ testing.TB, o *laravel.Options) {
		previous := o.Middleware
		o.Middleware = func(m *laravel.Middleware, cfg *config.Config) {
			previous(m, cfg)
			m.Global.Append(web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
				return next(r.WithContext(vite.WithCSPNonce(r.Context(), "n0nce")))
			}))
		}
	}))
	user := createUser(t, client, "Taylor", "taylor@example.com")
	body := client.ActingAs(user).Get("/pulse").AssertStatus(http.StatusOK).Body
	if got := strings.Count(body, `nonce="n0nce"`); got != 5 {
		t.Errorf("%d tags carry the nonce, want the font, the stylesheet, the style and both scripts", got)
	}
	if strings.Contains(body, `onclick=`) || strings.Contains(body, ` style="`) {
		t.Error("the page has inline handlers or styles, which a strict policy blocks")
	}
}
