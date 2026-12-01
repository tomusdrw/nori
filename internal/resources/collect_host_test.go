package resources

import (
	"errors"
	"math"
	"testing"
	"time"
)

func TestHostProcParsers(t *testing.T) {
	statA := []byte(`cpu  1000 100 400 8000 500 0 0 0 50 10
cpu0 500 50 200 4000 250 0 0 0 25 5
cpu1 500 50 200 4000 250 0 0 0 25 5
intr 12345
`)
	statB := []byte(`cpu  1200 100 500 8600 600 0 0 0 80 10
cpu0 600 50 250 4300 300 0 0 0 40 5
cpu1 600 50 250 4300 300 0 0 0 40 5
`)
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	a, err := parseProcStat(statA, t0)
	if err != nil {
		t.Fatal(err)
	}
	if a.cores != 2 || a.total != 10000 || a.idle != 8500 {
		t.Fatalf("unexpected statA: %+v", a)
	}
	b, err := parseProcStat(statB, t0.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	pct, ok := hostCPUPercent(a, b)
	if !ok || math.Abs(pct-30.0) > 0.001 {
		t.Fatalf("hostCPUPercent = %v (ok=%v), want 30.0", pct, ok)
	}
	if _, ok := hostCPUPercent(a, hostCPUSample{at: t0.Add(10 * time.Minute), total: 20000, idle: 15000}); ok {
		t.Fatal("stale baseline produced CPU percentage")
	}

	memWithAvail := []byte("MemTotal:       16384000 kB\nMemFree:         2000000 kB\nMemAvailable:   12288000 kB\n")
	used, total, ok := parseProcMeminfo(memWithAvail)
	if !ok || total != 16384000*1024 || used != 4096000*1024 {
		t.Fatalf("meminfo(avail) = used=%v total=%v ok=%v", used, total, ok)
	}
	memFallback := []byte("MemTotal:       10000 kB\nMemFree:         1000 kB\nBuffers:         1000 kB\nCached:          2000 kB\n")
	used, total, ok = parseProcMeminfo(memFallback)
	if !ok || total != 10000*1024 || used != 6000*1024 {
		t.Fatalf("meminfo(fallback) = used=%v total=%v ok=%v", used, total, ok)
	}

	l1, l5, l15, ok := parseProcLoadavg([]byte("0.42 0.38 0.31 1/240 12345\n"))
	if !ok || l1 != 0.42 || l5 != 0.38 || l15 != 0.31 {
		t.Fatalf("loadavg = %v %v %v ok=%v", l1, l5, l15, ok)
	}
}

func TestCollectorHostStreamIndependentOfDocker(t *testing.T) {
	c, f, _, _ := collectorFixture(t)
	f.Err = errors.New("docker daemon unreachable")
	c.hostWarmup = time.Millisecond

	statReads := 0
	stats := [][]byte{
		[]byte("cpu  1000 0 0 9000 0 0 0 0\ncpu0 500 0 0 4500 0 0 0 0\ncpu1 500 0 0 4500 0 0 0 0\n"),
		[]byte("cpu  1250 0 0 9750 0 0 0 0\ncpu0 625 0 0 4875 0 0 0 0\ncpu1 625 0 0 4875 0 0 0 0\n"),
		[]byte("cpu  1750 0 0 10250 0 0 0 0\ncpu0 875 0 0 5125 0 0 0 0\ncpu1 875 0 0 5125 0 0 0 0\n"),
	}
	c.readProc = func(path string) ([]byte, error) {
		switch path {
		case "/proc/stat":
			i := min(statReads, len(stats)-1)
			statReads++
			return stats[i], nil
		case "/proc/meminfo":
			return []byte("MemTotal: 8000 kB\nMemAvailable: 6000 kB\n"), nil
		case "/proc/loadavg":
			return []byte("0.75 0.50 0.25 1/100 1\n"), nil
		default:
			return nil, errors.New("unexpected proc path")
		}
	}

	rows := mustCollect(t, c, "host")
	r := rows["host:system"]
	if r.Kind != "host" || r.State != "available" {
		t.Fatalf("unexpected host reading: %+v", r)
	}
	if math.Abs(r.Values["cpu"]-25.0) > 0.001 || r.Values["cpus"] != 2 || math.Abs(r.Values["memory_percent"]-25.0) > 0.001 || r.Values["load1"] != 0.75 {
		t.Fatalf("unexpected initial host values: %+v", r.Values)
	}

	rows = mustCollect(t, c, "host")
	r = rows["host:system"]
	if math.Abs(r.Values["cpu"]-50.0) > 0.001 {
		t.Fatalf("unexpected second host cpu value: %+v", r.Values)
	}

	c.readProc = func(string) ([]byte, error) { return nil, errors.New("proc unavailable") }
	rows = mustCollect(t, c, "host")
	if rows["host:system"].State != "unavailable" || len(rows["host:system"].Values) != 0 {
		t.Fatalf("expected unavailable host reading: %+v", rows["host:system"])
	}
}
