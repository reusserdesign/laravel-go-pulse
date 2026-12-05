package pulse

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestPHPPatterns(t *testing.T) {
	for _, c := range []struct {
		pattern, value string
		match          bool
	}{
		{"#^/api#", "/api/users", true},
		{"#^/api#", "/web", false},
		{"/^illuminate:/i", "ILLUMINATE:cache", true},
		{`/^App\\Jobs\\Import/`, `App\Jobs\ImportOrders`, true},
		{"{^/admin}", "/admin", true},
		{`#^/pulse$#`, "/pulse", true},
		{`/(?:"pulse_[\w]+?"|` + "`pulse_[\\w]+?`" + `)/`, "select * from `pulse_entries`", true},
	} {
		re, err := compilePattern(c.pattern)
		if err != nil {
			t.Errorf("%s: %v", c.pattern, err)

			continue
		}
		if got := re.MatchString(c.value); got != c.match {
			t.Errorf("%s matching %s: got %v", c.pattern, c.value, got)
		}
	}
	for _, bad := range []string{"", "^/api", "#^/api", "/a/x", `/(["'])a\1/`} {
		if _, err := compilePattern(bad); err == nil {
			t.Errorf("%q compiled", bad)
		}
	}
}

func TestGroupReplacements(t *testing.T) {
	groups, err := compileGroups([]Group{
		{Pattern: `#^https?://([^/]*).*$#`, Replacement: `\1`},
		{Pattern: `#/(\d+)#`, Replacement: "/$1/${1}/$"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := groups.apply("https://api.github.com/repos/1"); got != "api.github.com" {
		t.Errorf("got %s", got)
	}
	if got := groups[1].pattern.ReplaceAllString("/7", groups[1].replacement); got != "/7/7/$" {
		t.Errorf("got %s", got)
	}
	if got := groups.apply("no match"); got != "no match" {
		t.Errorf("got %s", got)
	}
}

func TestThresholds(t *testing.T) {
	th, err := compileThreshold(Threshold{Default: 1000, Patterns: []PatternThreshold{{Pattern: "#^/admin#", Milliseconds: 500}, {Pattern: "default", Milliseconds: 2000}}})
	if err != nil {
		t.Fatal(err)
	}
	if th.of("/admin/users") != 500 || th.of("/home") != 2000 || !th.under(1999, "/home") || th.under(500, "/admin") {
		t.Errorf("got %+v", th)
	}
}

func TestIntervals(t *testing.T) {
	for text, want := range map[string]time.Duration{
		"7 days": 7 * 24 * time.Hour, "12 hours 30 minutes": 12*time.Hour + 30*time.Minute,
		"90m": 90 * time.Minute, "1 week": 7 * 24 * time.Hour, "2d": 48 * time.Hour,
	} {
		if got, err := parseInterval(text); err != nil || got != want {
			t.Errorf("%s: got %v, %v", text, got, err)
		}
	}
	for _, bad := range []string{"", "soon", "7 fortnights"} {
		if _, err := parseInterval(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

func TestKeysMatchPHPsJSON(t *testing.T) {
	if got := jsonKey("GET", "/café/{id}", "😀", nil); got != `["GET","\/caf\u00e9\/{id}","\ud83d\ude00",null]` {
		t.Errorf("got %s", got)
	}
}

func TestDeterministicSampling(t *testing.T) {
	kept := 0
	for i := range 1000 {
		seed := fmt.Sprint(i)
		if sampleDeterministically(seed, 0.3) != sampleDeterministically(seed, 0.3) {
			t.Fatal("the same seed was sampled differently")
		}
		if sampleDeterministically(seed, 0.3) {
			kept++
		}
	}
	if kept < 230 || kept > 370 {
		t.Errorf("kept %d of 1000 at 0.3", kept)
	}
	if !sampleDeterministically("x", 1) || sampleDeterministically("x", 0) {
		t.Error("rates 1 and 0 aren't always and never")
	}
}

type typed struct{}

func (typed) Error() string { return "typed" }

func TestErrorTypes(t *testing.T) {
	if got := errorType(fmt.Errorf("wrapped: %w", typed{})); got != "pulse.typed" {
		t.Errorf("got %s", got)
	}
	if got := errorType(errors.New("plain")); got != "*errors.errorString" {
		t.Errorf("got %s", got)
	}
}

func TestStackLocations(t *testing.T) {
	r := &recorders{basePath: "/srv/app"}
	stack := "goroutine 1 [running]:\nruntime/debug.Stack()\n\t/go/src/runtime/debug/stack.go:26 +0x5e\npanic({0x1, 0x2})\n\t/go/src/runtime/panic.go:770 +0x132\ngo.laravel.com/web.(*Kernel).serve(...)\n\t/mod/web/kernel.go:10 +0x1\napp/handlers.Show(0x1)\n\t/srv/app/handlers/show.go:42 +0x1d\n"
	if got := r.stackLocation(stack); got != "handlers/show.go:42" {
		t.Errorf("got %q", got)
	}
}

func TestSystemReadings(t *testing.T) {
	if cpu, err := darwinCPU([]byte("Processes: 1\nCPU usage: 6.66% user, 13.33% sys, 80.0% idle\n")); err != nil || cpu != 19 {
		t.Errorf("darwin cpu %d %v", cpu, err)
	}
	first := []byte("cpu  100 0 100 800 0 0 0 0 0 0\ncpu0 1 2 3\n")
	second := []byte("cpu  150 0 150 900 0 0 0 0 0 0\n")
	if cpu, err := linuxCPU(first, second); err != nil || cpu != 50 {
		t.Errorf("linux cpu %d %v", cpu, err)
	}
	total, used, err := linuxMemory([]byte("MemTotal:       8388608 kB\nMemFree: 1 kB\nMemAvailable:   2097152 kB\n"))
	if err != nil || total != 8192 || used != 6144 {
		t.Errorf("linux memory %d %d %v", total, used, err)
	}
	total, used, err = darwinMemory([]byte("17179869184\n"), []byte("Mach Virtual Memory Statistics:\nPages free:   262144.\n"), 16384)
	if err != nil || total != 16384 || used != 12288 {
		t.Errorf("darwin memory %d %d %v", total, used, err)
	}
}
