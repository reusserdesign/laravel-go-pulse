package pulse

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/cache"
	"go.laravel.com/str"
)

// cache returns the store that PULSE_CACHE_DRIVER names, or the default one.
func (p *Pulse) cache(ctx context.Context) *cache.Cache {
	if p.config.Cache != "" {
		return cache.Use(p.config.Cache).Resolve(ctx)
	}

	return cache.From(ctx)
}

// throttle runs record at most once every interval for each pulse:check
// process, as PHP's Throttling does.
func (p *Pulse) throttle(ctx context.Context, interval time.Duration, beat SharedBeat, name string, record func() error) error {
	store := p.cache(ctx)
	key := "laravel:pulse:throttle:" + beat.Instance + ":" + name
	lastRunAt, found, err := store.Get[int64](ctx, key)
	if err != nil {
		return err
	}
	if found && time.Unix(lastRunAt, 0).Add(interval).After(beat.Time) {
		return nil
	}
	if err := record(); err != nil {
		return err
	}

	return store.Put(ctx, key, beat.Time.Unix(), interval)
}

// systemReading is the system value the Servers card shows.
type systemReading struct {
	Name        string           `json:"name"`
	CPU         int              `json:"cpu"`
	MemoryUsed  int              `json:"memory_used"`
	MemoryTotal int              `json:"memory_total"`
	Storage     []storageReading `json:"storage"`
}

type storageReading struct {
	Directory string `json:"directory"`
	Total     int    `json:"total"`
	Used      int    `json:"used"`
}

// recordServer is the Servers recorder: every 15 seconds of pulse:check, the
// server's CPU, memory and disks.
func (p *Pulse) recordServer(ctx context.Context, beat SharedBeat) error {
	if !p.shouldRecord(ctx) {
		return nil
	}

	return p.throttle(ctx, 15*time.Second, beat, `Laravel\Pulse\Recorders\Servers`, func() error {
		cfg := p.config.Recorders.Servers
		slug := str.Slug(cfg.ServerName)
		detectMemory, detectCPU := cfg.DetectMemory, cfg.DetectCPU
		if detectMemory == nil {
			detectMemory = memory
		}
		if detectCPU == nil {
			detectCPU = cpu
		}
		total, used, err := detectMemory()
		if err != nil {
			return err
		}
		usage, err := detectCPU()
		if err != nil {
			return err
		}

		p.Record(ctx, NewEntry("cpu", slug).WithValue(int64(usage)).At(beat.Time).Avg().OnlyBuckets())
		p.Record(ctx, NewEntry("memory", slug).WithValue(int64(used)).At(beat.Time).Avg().OnlyBuckets())

		reading := systemReading{Name: cfg.ServerName, CPU: usage, MemoryUsed: used, MemoryTotal: total, Storage: []storageReading{}}
		for _, directory := range cfg.Directories {
			totalBytes, freeBytes, err := diskSpace(directory)
			if err != nil {
				continue
			}
			totalMB := int(math.Round(float64(totalBytes) / 1024 / 1024))
			reading.Storage = append(reading.Storage, storageReading{
				Directory: directory,
				Total:     totalMB,
				Used:      int(math.Round(float64(totalMB) - float64(freeBytes)/1024/1024)),
			})
		}
		system, err := json.Marshal(reading)
		if err != nil {
			return err
		}
		p.Set(ctx, NewValue("system", slug, string(system)).At(beat.Time))

		return nil
	})
}

var errUnsupported = fmt.Errorf("the pulse:check command does not currently support %s: set ServersConfig's DetectCPU and DetectMemory", runtime.GOOS)

// cpu reads the CPU's usage in percent: from top on macOS, as PHP does, and
// from /proc/stat on Linux.
func cpu() (int, error) {
	switch runtime.GOOS {
	case "darwin":
		out, err := exec.Command("top", "-l", "1", "-n", "0").Output()
		if err != nil {
			return 0, err
		}

		return darwinCPU(out)
	case "linux":
		first, err := os.ReadFile("/proc/stat")
		if err != nil {
			return 0, err
		}
		time.Sleep(200 * time.Millisecond)
		second, err := os.ReadFile("/proc/stat")
		if err != nil {
			return 0, err
		}

		return linuxCPU(first, second)
	}

	return 0, errUnsupported
}

var darwinCPULine = regexp.MustCompile(`CPU usage:\s*([\d.]+)% user,\s*([\d.]+)% sys`)

// darwinCPU reads user plus system time from top's "CPU usage" line.
func darwinCPU(top []byte) (int, error) {
	match := darwinCPULine.FindSubmatch(top)
	if match == nil {
		return 0, errors.New("pulse: top printed no CPU usage")
	}
	user, _ := strconv.ParseFloat(string(match[1]), 64)
	system, _ := strconv.ParseFloat(string(match[2]), 64)

	return int(user + system), nil
}

// linuxCPU returns the share of time the CPUs were busy between two
// readings of /proc/stat.
func linuxCPU(first, second []byte) (int, error) {
	idle1, total1, err := procStat(first)
	if err != nil {
		return 0, err
	}
	idle2, total2, err := procStat(second)
	if err != nil {
		return 0, err
	}
	if total2 <= total1 {
		return 0, nil
	}

	return int(100 * (1 - float64(idle2-idle1)/float64(total2-total1))), nil
}

func procStat(stat []byte) (idle, total uint64, err error) {
	line, _, _ := bytes.Cut(stat, []byte("\n"))
	fields := strings.Fields(string(line))
	if len(fields) < 5 || fields[0] != "cpu" {
		return 0, 0, errors.New("pulse: /proc/stat has no cpu line")
	}
	for i, field := range fields[1:] {
		n, err := strconv.ParseUint(field, 10, 64)
		if err != nil {
			return 0, 0, err
		}
		total += n
		if i == 3 || i == 4 { // idle and iowait
			idle += n
		}
	}

	return idle, total, nil
}

// memory reads total and used memory in megabytes: total less free pages on
// macOS, and total less available on Linux, as PHP does.
func memory() (total, used int, err error) {
	switch runtime.GOOS {
	case "darwin":
		size, err := exec.Command("sysctl", "-n", "hw.memsize").Output()
		if err != nil {
			return 0, 0, err
		}
		vmStat, err := exec.Command("vm_stat").Output()
		if err != nil {
			return 0, 0, err
		}

		return darwinMemory(size, vmStat, os.Getpagesize())
	case "linux":
		meminfo, err := os.ReadFile("/proc/meminfo")
		if err != nil {
			return 0, 0, err
		}

		return linuxMemory(meminfo)
	}

	return 0, 0, errUnsupported
}

var pagesFree = regexp.MustCompile(`Pages free:\s*(\d+)`)

func darwinMemory(memsize, vmStat []byte, pageSize int) (total, used int, err error) {
	bytesTotal, err := strconv.ParseInt(strings.TrimSpace(string(memsize)), 10, 64)
	if err != nil {
		return 0, 0, err
	}
	match := pagesFree.FindSubmatch(vmStat)
	if match == nil {
		return 0, 0, errors.New("pulse: vm_stat printed no free pages")
	}
	free, _ := strconv.ParseInt(string(match[1]), 10, 64)
	total = int(bytesTotal / 1024 / 1024)

	return total, total - int(free*int64(pageSize)/1024/1024), nil
}

func linuxMemory(meminfo []byte) (total, used int, err error) {
	values := map[string]int64{}
	scanner := bufio.NewScanner(bytes.NewReader(meminfo))
	for scanner.Scan() {
		name, rest, ok := strings.Cut(scanner.Text(), ":")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) > 0 {
			values[name], _ = strconv.ParseInt(fields[0], 10, 64)
		}
	}
	memTotal, ok := values["MemTotal"]
	if !ok {
		return 0, 0, errors.New("pulse: /proc/meminfo has no MemTotal")
	}
	total = int(memTotal / 1024)

	return total, total - int(values["MemAvailable"]/1024), nil
}
