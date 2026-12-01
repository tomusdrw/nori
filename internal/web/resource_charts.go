package web

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"nori/internal/resources"
	"nori/internal/store"
)

type resourceChart struct {
	label, current, peak, path string
}

type resourceMarker struct {
	x, label, url string
}

type resourceRange struct {
	key, startLabel, endLabel string
	markers                   []resourceMarker
}

type serviceResourceData struct {
	svc                          *store.Service
	view                         resourceView
	limits                       store.ResourceLimits
	containers, sources, logical resourceTable
	charts                       []resourceChart
	period                       resourceRange
	saved                        bool
}

func resourceWindow(value string) (string, time.Duration) {
	switch value {
	case "1h":
		return "1h", time.Hour
	case "30d":
		return "30d", 30 * 24 * time.Hour
	case "7d":
		return "7d", 7 * 24 * time.Hour
	default:
		return "24h", 24 * time.Hour
	}
}

func chartX(at, start, end time.Time) float64 {
	return 1000 * float64(at.Sub(start)) / float64(end.Sub(start))
}

func chartMarkers(deployments []*store.Deployment, start, end time.Time) []resourceMarker {
	var markers []resourceMarker
	for _, d := range deployments {
		if d.StartedAt.Before(start) || d.StartedAt.After(end) {
			continue
		}
		id := strconv.FormatInt(d.ID, 10)
		markers = append(markers, resourceMarker{
			x:     fmt.Sprintf("%.2f", chartX(d.StartedAt, start, end)),
			label: "Deployment #" + id + " · " + d.StartedAt.UTC().Format("02 Jan 15:04 MST") + " · " + d.Status,
			url:   "/deployments/" + id,
		})
	}
	return markers
}

func buildResourceChart(history []store.ResourceSnapshot, metric resourceMetric, current resourceValue, start, end time.Time, cadence time.Duration) resourceChart {
	chart := resourceChart{label: metric.label, current: current.text(metric.key)}
	type point struct {
		at    time.Time
		value resourceValue
	}
	points := make([]point, 0, len(history))
	var peak float64
	for _, sample := range history {
		v := measuredResource(sample.Readings, metric.key)
		points = append(points, point{sample.At, v})
		if v.known && v.number > peak {
			peak = v.number
		}
	}
	chart.peak = resources.FormatAmount(metric.key, peak)

	var path strings.Builder
	var previous point
	for _, p := range points {
		if p.value.known {
			y := 98.0
			if peak != 0 {
				y -= 96 * p.value.number / peak
			}
			// After raw data expires, the store retains one actual sample per hour.
			gap := 2 * cadence
			if previous.at.Before(end.Add(-24 * time.Hour)) {
				gap = max(gap, 75*time.Minute)
			}
			move := !previous.value.known || p.at.Sub(previous.at) > gap || !sameCoverage(previous.value, p.value)
			if move {
				// A short segment with a round cap makes an isolated sample visible.
				fmt.Fprintf(&path, "M%.2f %.2fh0.01", chartX(p.at, start, end), y)
			} else {
				fmt.Fprintf(&path, "L%.2f %.2f", chartX(p.at, start, end), y)
			}
		}
		previous = p
	}
	chart.path = path.String()
	return chart
}

type overviewChart struct {
	id, label, subtitle string
	accent, status      string
	current             string
	average, peak       string
	hasAverage          bool
	avgY                string
	maxLabel, midLabel  string
	startTick, midTick  string
	endTick             string
	linePath, areaPath  string
	pointsJSON          string
}

type overviewChartPoint struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
	T string  `json:"t"`
	V string  `json:"v"`
}

type hostMetricStats struct {
	Average float64
	Peak    float64
	Count   int
}

func overviewChartBuckets(rangeKey string) int {
	switch rangeKey {
	case "1h":
		return 60
	case "7d":
		return 168
	case "30d":
		return 180
	default:
		return 144
	}
}

func nicePercentCeiling(peak float64, fixedHundred bool) float64 {
	if fixedHundred || peak > 42 {
		return 100
	}
	if peak > 16 {
		return 50
	}
	return 20
}

func hostReadingMetric(readings []store.ResourceReading, key string) (float64, bool) {
	for _, r := range readings {
		if r.Kind != "host" || r.State == "unavailable" {
			continue
		}
		if v, ok := r.Values[key]; ok && !math.IsNaN(v) && !math.IsInf(v, 0) {
			return v, true
		}
	}
	return 0, false
}

func summarizeHostMetric(history []store.ResourceSnapshot, key string) hostMetricStats {
	var stats hostMetricStats
	var sum float64
	for _, sample := range history {
		v, ok := hostReadingMetric(sample.Readings, key)
		if !ok {
			continue
		}
		sum += v
		stats.Count++
		if stats.Count == 1 || v > stats.Peak {
			stats.Peak = v
		}
	}
	if stats.Count > 0 {
		stats.Average = sum / float64(stats.Count)
	}
	return stats
}

func hostSpecSummary(host resourceInventory) string {
	if host.stale {
		return ""
	}
	var parts []string
	if cpus := host.one("host:system", "cpus"); cpus.known && cpus.number > 0 {
		label := "cores"
		if int(math.Round(cpus.number)) == 1 {
			label = "core"
		}
		parts = append(parts, fmt.Sprintf("%d %s", int(math.Round(cpus.number)), label))
	}
	l1 := host.one("host:system", "load1")
	l5 := host.one("host:system", "load5")
	l15 := host.one("host:system", "load15")
	if l1.known && l5.known && l15.known {
		parts = append(parts, fmt.Sprintf("load %.2f / %.2f / %.2f", l1.number, l5.number, l15.number))
	}
	return strings.Join(parts, " · ")
}

func chartAxisTick(at time.Time, rangeKey string) string {
	u := at.UTC()
	if rangeKey == "7d" || rangeKey == "30d" {
		return u.Format("02 Jan")
	}
	return u.Format("15:04")
}

func buildOverviewCharts(history []store.ResourceSnapshot, host resourceInventory, policy resources.HostAlertPolicy, rangeKey string, start, end time.Time) []overviewChart {
	cpuSub := "Average host CPU utilization"
	if cpus := host.one("host:system", "cpus"); cpus.known && cpus.number > 0 {
		n := int(math.Round(cpus.number))
		if n == 1 {
			cpuSub = "Average across 1 core"
		} else {
			cpuSub = fmt.Sprintf("Average across %d cores", n)
		}
	}
	memSub := "Host RAM utilization"
	if used, total := host.one("host:system", "memory"), host.one("host:system", "memory_total"); used.known && total.known && total.number > 0 {
		memSub = fmt.Sprintf("%s of %s", resources.FormatAmount("memory", used.number), resources.FormatAmount("memory", total.number))
	}
	cpuVal := host.one("host:system", "cpu")
	memVal := host.one("host:system", "memory_percent")
	cpuChart := buildOverviewChart(history, cpuVal, "host-cpu", "Machine CPU", cpuSub, "cpu", "cpu", false, rangeKey, start, end)
	memChart := buildOverviewChart(history, memVal, "host-memory", "Machine memory", memSub, "memory_percent", "memory", true, rangeKey, start, end)
	if cpuVal.known && (policy.CPUWarningPercent > 0 || policy.CPUCriticalPercent > 0) {
		cpuChart.status = resources.HostMetricLevel(cpuVal.number, policy.CPUWarningPercent, policy.CPUCriticalPercent)
	}
	if memVal.known && (policy.MemoryWarningPercent > 0 || policy.MemoryCriticalPercent > 0) {
		memChart.status = resources.HostMetricLevel(memVal.number, policy.MemoryWarningPercent, policy.MemoryCriticalPercent)
	}
	return []overviewChart{cpuChart, memChart}
}

func buildOverviewChart(history []store.ResourceSnapshot, current resourceValue, id, label, subtitle, metricKey, accent string, fixedHundred bool, rangeKey string, start, end time.Time) overviewChart {
	mid := start.Add(end.Sub(start) / 2)
	chart := overviewChart{
		id:        id,
		label:     label,
		subtitle:  subtitle,
		accent:    accent,
		current:   current.text(metricKey),
		startTick: chartAxisTick(start, rangeKey),
		midTick:   chartAxisTick(mid, rangeKey),
		endTick:   chartAxisTick(end, rangeKey),
	}

	type samplePoint struct {
		at       time.Time
		value    float64
		memBytes float64
		hasBytes bool
		known    bool
	}
	points := make([]samplePoint, 0, len(history))
	var sum, peak float64
	count := 0
	for _, snap := range history {
		v, ok := hostReadingMetric(snap.Readings, metricKey)
		p := samplePoint{at: snap.At, value: v, known: ok}
		if metricKey == "memory_percent" {
			if b, hasB := hostReadingMetric(snap.Readings, "memory"); hasB {
				p.memBytes = b
				p.hasBytes = true
			}
		}
		points = append(points, p)
		if ok {
			sum += v
			count++
			if count == 1 || v > peak {
				peak = v
			}
		}
	}

	ceiling := nicePercentCeiling(peak, fixedHundred)
	chart.maxLabel = fmt.Sprintf("%.0f%%", ceiling)
	chart.midLabel = fmt.Sprintf("%.0f%%", ceiling/2)

	if count == 0 {
		return chart
	}

	avg := sum / float64(count)
	chart.average = resources.FormatAmount(metricKey, avg)
	chart.peak = resources.FormatAmount(metricKey, peak)
	chart.hasAverage = true

	yFor := func(v float64) float64 {
		clamped := min(max(v, 0), ceiling)
		return 98.0 - 94.0*(clamped/ceiling)
	}
	chart.avgY = fmt.Sprintf("%.2f", yFor(avg))

	buckets := overviewChartBuckets(rangeKey)
	bucketGap := max(2*resources.RuntimeInterval, 2*end.Sub(start)/time.Duration(buckets))

	var line, area strings.Builder
	var segStartX, segPrevX float64
	segPoints := 0
	var segBuf strings.Builder
	flushArea := func() {
		if segPoints >= 2 {
			fmt.Fprintf(&area, "M%.2f 98.00%sL%.2f 98.00Z", segStartX, segBuf.String(), segPrevX)
		}
		segBuf.Reset()
		segPoints = 0
	}

	var prev samplePoint
	hoverPoints := make([]overviewChartPoint, 0, count)
	for _, p := range points {
		if !p.known {
			flushArea()
			prev = p
			continue
		}
		x := min(max(chartX(p.at, start, end), 0), 1000)
		y := yFor(p.value)
		gap := bucketGap
		if prev.at.Before(end.Add(-24 * time.Hour)) {
			gap = max(gap, 75*time.Minute)
		}
		move := !prev.known || p.at.Sub(prev.at) > gap
		if move {
			flushArea()
			fmt.Fprintf(&line, "M%.2f %.2fh0.01", x, y)
			segStartX = x
			fmt.Fprintf(&segBuf, "L%.2f %.2f", x, y)
			segPoints = 1
		} else {
			fmt.Fprintf(&line, "L%.2f %.2f", x, y)
			fmt.Fprintf(&segBuf, "L%.2f %.2f", x, y)
			segPoints++
		}
		segPrevX = x
		prev = p

		valLabel := resources.FormatAmount(metricKey, p.value)
		if p.hasBytes {
			valLabel += " (" + resources.FormatAmount("memory", p.memBytes) + ")"
		}
		hoverPoints = append(hoverPoints, overviewChartPoint{
			X: math.Round(x) / 10.0,
			Y: math.Round(y*10) / 10.0,
			T: p.at.UTC().Format("02 Jan 15:04 UTC"),
			V: valLabel,
		})
	}
	flushArea()

	chart.linePath = line.String()
	chart.areaPath = area.String()
	if raw, err := json.Marshal(hoverPoints); err == nil {
		chart.pointsJSON = string(raw)
	}
	return chart
}

func (s *Server) handleServiceResources(w http.ResponseWriter, r *http.Request) {
	svc, err := s.getServiceByName(w, r)
	if err != nil {
		return
	}
	ctx := r.Context()
	now := time.Now()
	rangeKey, window := resourceWindow(r.URL.Query().Get("range"))
	start := now.Add(-window)
	view, err := s.loadResourceView(ctx, now)
	if err != nil {
		http.Error(w, "Could not load resource inventory", http.StatusInternalServerError)
		return
	}
	limits, err := s.store.ResourceLimits(ctx, svc.ID)
	if err != nil {
		http.Error(w, "Could not load resource settings", http.StatusInternalServerError)
		return
	}
	deployments, err := s.store.ListResourceDeployments(ctx, svc.ID, start, now)
	if err != nil {
		http.Error(w, "Could not load deployment history", http.StatusInternalServerError)
		return
	}
	data := serviceResourceData{svc: svc, view: view, limits: limits, containers: view.containers(svc.ID),
		sources: view.sourceTable(svc.ID, false), logical: view.sourceTable(svc.ID, true), saved: r.URL.Query().Get("saved") == "1",
		period: resourceRange{key: rangeKey, startLabel: start.UTC().Format("02 Jan 15:04 MST"), endLabel: now.UTC().Format("02 Jan 15:04 MST"), markers: chartMarkers(deployments, start, now)},
	}
	for _, q := range []struct {
		stream    string
		metrics   []resourceMetric
		inventory resourceInventory
		cadence   time.Duration
	}{
		{"runtime", runtimeMetrics, view.runtime, resources.RuntimeInterval},
		{"storage", []resourceMetric{{"bytes", "Storage used"}}, view.storage, resources.StorageInterval},
	} {
		history, err := s.store.ResourceChartHistory(ctx, q.stream, start, now, int(window/(q.cadence/2))+1, svc.ID)
		if err != nil {
			http.Error(w, "Could not load resource history", http.StatusInternalServerError)
			return
		}
		for _, metric := range q.metrics {
			current := q.inventory.subtotal(svc.ID, metric.key)
			data.charts = append(data.charts, buildResourceChart(history, metric, current, start, now, q.cadence))
		}
	}
	_ = serviceResourcesPage(data, s.csrf(r)).Render(ctx, w)
}
