package resources

import (
	"context"
	"errors"
	"math"
	"runtime"
	"strconv"
	"strings"
	"time"

	"nori/internal/store"
)

type hostCPUSample struct {
	at    time.Time
	total uint64
	idle  uint64
	cores int
}

func (c *Collector) host(ctx context.Context) ([]store.ResourceReading, error) {
	c.hostMu.Lock()
	defer c.hostMu.Unlock()

	readFile := c.readProc
	if readFile == nil {
		return nil, errors.New("host proc reader unavailable")
	}

	now := time.Now().UTC()
	values := map[string]float64{}

	if statData, err := readFile("/proc/stat"); err == nil {
		if current, err := parseProcStat(statData, now); err == nil {
			if current.cores > 0 {
				values["cpus"] = float64(current.cores)
			}
			// On the first sample after startup, take a brief baseline delta so the
			// dashboard has an immediate host CPU reading without waiting a full tick.
			if c.prevHost.at.IsZero() && c.hostWarmup > 0 {
				timer := time.NewTimer(c.hostWarmup)
				select {
				case <-ctx.Done():
					timer.Stop()
					return nil, ctx.Err()
				case <-timer.C:
				}
				if secondData, err := readFile("/proc/stat"); err == nil {
					if second, err := parseProcStat(secondData, time.Now().UTC()); err == nil {
						c.prevHost = current
						current = second
					}
				}
			}
			if pct, ok := hostCPUPercent(c.prevHost, current); ok {
				values["cpu"] = pct
			}
			c.prevHost = current
		}
	}

	if memData, err := readFile("/proc/meminfo"); err == nil {
		if used, total, ok := parseProcMeminfo(memData); ok {
			values["memory"] = used
			values["memory_total"] = total
			if total > 0 {
				values["memory_percent"] = clampPercent(100 * used / total)
			}
		}
	}

	if loadData, err := readFile("/proc/loadavg"); err == nil {
		if l1, l5, l15, ok := parseProcLoadavg(loadData); ok {
			values["load1"] = l1
			values["load5"] = l5
			values["load15"] = l15
		}
	}

	reading := store.ResourceReading{
		Key:   "host:system",
		Name:  "Machine",
		Kind:  "host",
		State: "unavailable",
	}
	if len(values) > 0 {
		reading.State = "available"
		reading.Values = values
	}
	return []store.ResourceReading{reading}, ctx.Err()
}

func hostCPUPercent(before, now hostCPUSample) (float64, bool) {
	if before.at.IsZero() {
		return 0, false
	}
	elapsed := now.at.Sub(before.at)
	if elapsed <= 0 || elapsed > RuntimeFreshness || now.total <= before.total {
		return 0, false
	}
	totalDelta := now.total - before.total
	var idleDelta uint64
	if now.idle > before.idle {
		idleDelta = now.idle - before.idle
	}
	if idleDelta > totalDelta {
		idleDelta = totalDelta
	}
	busy := totalDelta - idleDelta
	return clampPercent(100 * float64(busy) / float64(totalDelta)), true
}

func clampPercent(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

func parseProcStat(data []byte, at time.Time) (hostCPUSample, error) {
	var sample hostCPUSample
	sample.at = at
	found := false
	for line := range strings.Lines(string(data)) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "cpu ") {
			fields := strings.Fields(line)
			if len(fields) < 5 {
				return hostCPUSample{}, errors.New("incomplete cpu line in /proc/stat")
			}
			// Linux accounts guest and guest_nice inside user and nice, so sum up to steal (8 fields).
			limit := min(len(fields), 9)
			var nums [8]uint64
			for i := 1; i < limit; i++ {
				n, err := strconv.ParseUint(fields[i], 10, 64)
				if err != nil {
					return hostCPUSample{}, err
				}
				nums[i-1] = n
				sample.total += n
			}
			sample.idle = nums[3] + nums[4] // idle + iowait
			found = true
			continue
		}
		if strings.HasPrefix(line, "cpu") && len(line) > 3 && line[3] >= '0' && line[3] <= '9' {
			sample.cores++
		}
	}
	if !found {
		return hostCPUSample{}, errors.New("missing aggregate cpu line in /proc/stat")
	}
	if sample.cores == 0 {
		sample.cores = runtime.NumCPU()
	}
	return sample, nil
}

func parseProcMeminfo(data []byte) (used, total float64, ok bool) {
	var memTotal, memAvail, memFree, buffers, cached uint64
	var hasTotal, hasAvail, hasFree bool
	for line := range strings.Lines(string(data)) {
		key, rest, cut := strings.Cut(line, ":")
		if !cut {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			continue
		}
		n, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			continue
		}
		switch key {
		case "MemTotal":
			memTotal, hasTotal = n, true
		case "MemAvailable":
			memAvail, hasAvail = n, true
		case "MemFree":
			memFree, hasFree = n, true
		case "Buffers":
			buffers = n
		case "Cached":
			cached = n
		}
	}
	if !hasTotal || memTotal == 0 {
		return 0, 0, false
	}
	avail := memAvail
	if !hasAvail {
		if !hasFree {
			return 0, 0, false
		}
		avail = memFree + buffers + cached
	}
	if avail > memTotal {
		avail = memTotal
	}
	return float64(memTotal-avail) * 1024, float64(memTotal) * 1024, true
}

func parseProcLoadavg(data []byte) (l1, l5, l15 float64, ok bool) {
	fields := strings.Fields(string(data))
	if len(fields) < 3 {
		return 0, 0, 0, false
	}
	var err1, err2, err3 error
	l1, err1 = strconv.ParseFloat(fields[0], 64)
	l5, err2 = strconv.ParseFloat(fields[1], 64)
	l15, err3 = strconv.ParseFloat(fields[2], 64)
	if err1 != nil || err2 != nil || err3 != nil || l1 < 0 || l5 < 0 || l15 < 0 {
		return 0, 0, 0, false
	}
	return l1, l5, l15, true
}
