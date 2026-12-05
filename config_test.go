package pulse_test

import (
	"strings"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/laraveltest"

	pulse "github.com/reusserdesign/laravel-go-pulse"
)

func start(env map[string]string, pkg *pulse.Package[User]) error {
	_, err := laravel.New(laravel.Options{
		Config:   laraveltest.Config(),
		Env:      config.NewEnv(env),
		Packages: []laravel.Package{pkg},
	})

	return err
}

func TestBadSettingsStopTheApplication(t *testing.T) {
	for name, c := range map[string]struct {
		env  map[string]string
		pkg  *pulse.Package[User]
		want string
	}{
		"pattern":       {nil, pulse.New[User](func(cfg *pulse.Config) { cfg.Recorders.SlowQueries.Ignore = []string{"no delimiters"} }), "has no delimiters"},
		"backreference": {nil, pulse.New[User](func(cfg *pulse.Config) { cfg.Recorders.SlowQueries.Ignore = []string{`/(["'])x\1/`} }), "isn't valid"},
		"ingest":        {map[string]string{"PULSE_INGEST_DRIVER": "kafka"}, pulse.New[User](), "PULSE_INGEST_DRIVER"},
		"storage":       {map[string]string{"PULSE_STORAGE_DRIVER": "files"}, pulse.New[User](), "PULSE_STORAGE_DRIVER"},
		"sample rate":   {map[string]string{"PULSE_SLOW_JOBS_SAMPLE_RATE": "2"}, pulse.New[User](), "PULSE_SLOW_JOBS_SAMPLE_RATE"},
		"keep":          {map[string]string{"PULSE_STORAGE_KEEP": "forever"}, pulse.New[User](), "PULSE_STORAGE_KEEP"},
	} {
		if err := start(c.env, c.pkg); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want an error about %s", name, err, c.want)
		}
	}
}

func TestSettingsComeFromTheEnvironment(t *testing.T) {
	client := newApp(t, nil, laraveltest.Env(map[string]string{
		"PULSE_PATH":                      "/monitor/",
		"PULSE_STORAGE_KEEP":              "3 days",
		"PULSE_INGEST_BUFFER":             "100",
		"PULSE_SERVER_NAME":               "web-9",
		"PULSE_SERVER_DIRECTORIES":        "/:/data",
		"PULSE_SLOW_QUERIES_THRESHOLD":    "250",
		"PULSE_USER_REQUESTS_SAMPLE_RATE": "0.25",
		"PULSE_EXCEPTIONS_LOCATION":       "false",
	}))
	cfg := pulse.From(client.Context()).Config()
	if cfg.Path != "monitor" || cfg.Storage.Keep != 72*time.Hour || cfg.Ingest.Buffer != 100 {
		t.Errorf("got %+v", cfg)
	}
	r := cfg.Recorders
	if r.Servers.ServerName != "web-9" || len(r.Servers.Directories) != 2 || r.SlowQueries.Threshold.Default != 250 ||
		r.UserRequests.SampleRate != 0.25 || r.Exceptions.Location {
		t.Errorf("got %+v", r)
	}
	if r.SlowRequests.Ignore[0] != "#^/monitor$#" {
		t.Errorf("the dashboard's path isn't ignored: %v", r.SlowRequests.Ignore)
	}
	if len(r.CacheInteractions.Ignore) != len(pulse.DefaultVendorCacheKeys()) {
		t.Errorf("the vendor cache keys aren't ignored")
	}
}
