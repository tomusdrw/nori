package web

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"nori/internal/backup"
	"nori/internal/resources"
	"nori/internal/store"
)

type resourceMetric struct{ key, label string }

var runtimeMetrics = []resourceMetric{
	{"cpu", "CPU"}, {"memory", "Memory used"}, {"limit", "Memory limit"},
	{"rx", "Network in"}, {"tx", "Network out"}, {"read", "Disk read"}, {"write", "Disk write"}, {"pids", "Processes / threads"},
}

var storageMetrics = []resourceMetric{{"bytes", "Current use"}, {"day", "24h growth"}, {"week", "7d growth"}}

type resourceValue struct {
	incompleteInventory bool
	number              float64
	known               bool
	unlimited           bool
	missing             []string
}

func (v resourceValue) text(key string) string {
	if v.unlimited {
		return "Unlimited"
	}
	if !v.known {
		return "Unavailable"
	}
	label := resources.FormatAmount(key, v.number)
	if len(v.missing) != 0 {
		return label + " (partial)"
	}
	return label
}

func sameCoverage(a, b resourceValue) bool {
	return !a.incompleteInventory && !b.incompleteInventory && slices.Equal(a.missing, b.missing)
}

func resourceChange(current, baseline resourceValue) resourceValue {
	if !current.known || !baseline.known || !sameCoverage(current, baseline) {
		return resourceValue{}
	}
	current.number -= baseline.number
	return current
}

func logicalResource(kind string) bool {
	return kind == "postgres-database" || kind == "postgres-table"
}

func readingValue(r store.ResourceReading, key string) resourceValue {
	if r.State == "unavailable" || r.State == "stopped" {
		return resourceValue{}
	}
	if key == "limit" && r.Values["unlimited"] == 1 {
		return resourceValue{unlimited: true}
	}
	n, ok := r.Values[key]
	return resourceValue{number: n, known: ok}
}

// The instance total traverses the inventory once, including sources with no owner.
// A service subtotal includes the full size of each attached shared source.
func measuredResource(readings []store.ResourceReading, key string) resourceValue {
	var result resourceValue
	for _, r := range readings {
		if logicalResource(r.Kind) || r.State == "stopped" {
			continue
		}
		if r.Kind == "inventory" {
			result.incompleteInventory = true
		}
		v := readingValue(r, key)
		if v.unlimited {
			return v
		}
		if !v.known {
			result.missing = append(result.missing, r.Key)
			continue
		}
		result.number += v.number
		result.known = true
	}
	sort.Strings(result.missing)
	return result
}

func resourceFresh(s store.ResourceSnapshot, target time.Time, tolerance time.Duration) bool {
	return !s.At.IsZero() && !s.At.After(target) && target.Sub(s.At) <= tolerance
}

type resourceSamples struct {
	host, runtime, storage, day, week store.ResourceSnapshot
}

func (s *Server) resourceSamples(ctx context.Context, now time.Time) (resourceSamples, error) {
	var samples resourceSamples
	for _, q := range []struct {
		stream string
		at     time.Time
		dest   *store.ResourceSnapshot
	}{
		{"host", now, &samples.host},
		{"runtime", now, &samples.runtime}, {"storage", now, &samples.storage},
		{"storage", now.Add(-24 * time.Hour), &samples.day}, {"storage", now.Add(-7 * 24 * time.Hour), &samples.week},
	} {
		result, err := s.store.LatestResourceSnapshot(ctx, q.stream, q.at)
		if err != nil {
			return samples, err
		}
		*q.dest = result
	}
	return samples, nil
}

type resourceInventory struct {
	incomplete bool
	at         time.Time
	stale      bool
	all        []store.ResourceReading
	byService  map[int64][]store.ResourceReading
	byKey      map[string]store.ResourceReading
	unknown    []store.ResourceReading
}

func indexResources(s store.ResourceSnapshot, at time.Time, tolerance time.Duration) resourceInventory {
	idx := resourceInventory{at: s.At, stale: !resourceFresh(s, at, tolerance), all: s.Readings, byService: make(map[int64][]store.ResourceReading), byKey: make(map[string]store.ResourceReading)}
	for _, r := range s.Readings {
		idx.byKey[r.Key] = r
		if r.Kind == "inventory" {
			idx.incomplete = true
		}
		if len(r.Services) == 0 {
			idx.byService[0] = append(idx.byService[0], r)
			if r.Kind == "inventory" {
				idx.unknown = append(idx.unknown, r)
			}
		}
		for _, id := range r.Services {
			idx.byService[id] = append(idx.byService[id], r)
		}
	}
	return idx
}

func (idx resourceInventory) subtotal(id int64, metric string) resourceValue {
	if idx.stale {
		return resourceValue{}
	}
	rows := idx.byService[id]
	if id < 0 {
		rows = idx.all
	}
	value := measuredResource(rows, metric)
	if id > 0 {
		for _, r := range idx.unknown {
			value.incompleteInventory = true
			value.missing = append(value.missing, r.Key)
		}
		sort.Strings(value.missing)
	}
	return value
}

func (idx resourceInventory) one(key, metric string) resourceValue {
	if idx.stale {
		return resourceValue{}
	}
	return readingValue(idx.byKey[key], metric)
}

// A complete Docker inventory establishes zero prior usage for a new object.
// Optional directory measurements and unsupported metrics carry no such evidence.
func (idx resourceInventory) sourceBaseline(r store.ResourceReading) resourceValue {
	if idx.stale {
		return resourceValue{}
	}
	if old, ok := idx.byKey[r.Key]; ok {
		return readingValue(old, "bytes")
	}
	id, ok := strings.CutPrefix(r.Key, r.Kind+":")
	if !ok {
		return resourceValue{}
	}
	switch r.Kind {
	case "volume", "postgres-volume":
		for _, kind := range []string{"volume", "postgres-volume"} {
			if old, ok := idx.byKey[kind+":"+id]; ok {
				return readingValue(old, "bytes")
			}
			if _, ok := idx.byKey[kind+":missing:"+id]; ok {
				return resourceValue{}
			}
		}
	case "logs", "writable":
		// A known container without this measurement has an unknown baseline.
		for _, kind := range []string{"logs", "writable"} {
			if _, ok := idx.byKey[kind+":"+id]; ok {
				return resourceValue{}
			}
		}
	default:
		return resourceValue{}
	}
	return resourceValue{known: !idx.incomplete}
}

func (idx resourceInventory) timestamp() string {
	if idx.at.IsZero() {
		return "No samples yet"
	}
	s := idx.at.UTC().Format("02 Jan 15:04 MST")
	if idx.stale {
		return s + " · stale"
	}
	return s
}

type resourceRow struct {
	name, url, detail string
	values            map[string]resourceValue
}

type resourceTable struct {
	title, first, context string
	columns               []resourceMetric
	rows                  []resourceRow
	sortKey, order        string
	rangeKey              string
	sortable              bool
}

func (t *resourceTable) rank(key, order string) {
	t.sortable = true
	t.sortKey = t.columns[0].key
	for _, col := range t.columns {
		if col.key == key {
			t.sortKey = key
		}
	}
	t.order = "desc"
	if key == t.sortKey && order == "asc" {
		t.order = "asc"
	}
	sort.SliceStable(t.rows, func(i, j int) bool {
		a, b := t.rows[i].values[t.sortKey], t.rows[j].values[t.sortKey]
		aAvailable, bAvailable := a.known || a.unlimited, b.known || b.unlimited
		if aAvailable != bAvailable {
			return aAvailable
		}
		if a.unlimited != b.unlimited {
			if t.order == "asc" {
				return b.unlimited
			}
			return a.unlimited
		}
		if a.number == b.number {
			return t.rows[i].name < t.rows[j].name
		}
		if t.order == "asc" {
			return a.number < b.number
		}
		return a.number > b.number
	})
}

func (t resourceTable) anchor() string {
	return strings.ToLower(strings.ReplaceAll(t.title, " ", "-"))
}

func (t resourceTable) sortLabel() string {
	for _, col := range t.columns {
		if col.key == t.sortKey {
			if t.order == "asc" {
				return col.label + " ↑"
			}
			return col.label + " ↓"
		}
	}
	return ""
}

func (t resourceTable) sortURL(key string) string {
	order := "desc"
	if key == t.sortKey && t.order == "desc" {
		order = "asc"
	}
	query := "?sort=" + key + "&order=" + order
	if t.rangeKey != "" {
		query += "&range=" + url.QueryEscape(t.rangeKey)
	}
	return query + "#" + t.anchor()
}

func (t resourceTable) sortDirection(key string) string {
	if key != t.sortKey {
		return "none"
	}
	if t.order == "asc" {
		return "ascending"
	}
	return "descending"
}

func serviceResourcesURL(name string) string {
	return "/services/" + url.PathEscape(name) + "/resources"
}

func sourceKind(kind string) string {
	switch kind {
	case "volume":
		return "Docker volume"
	case "postgres-volume":
		return "PostgreSQL volume"
	case "directory":
		return "Host directory"
	case "writable":
		return "Writable layer"
	case "logs":
		return "Container logs"
	case "backup":
		return "Local backup archives"
	case "postgres-database":
		return "PostgreSQL database"
	case "postgres-table":
		return "PostgreSQL table"
	case "inventory":
		return "Inventory"
	default:
		return kind
	}
}

func resourceOwners(ids []int64, services map[int64]string) string {
	if len(ids) == 0 {
		return "Unattributed"
	}
	var names []string
	for _, id := range ids {
		name := services[id]
		if name == "" {
			name = fmt.Sprintf("Service #%d", id)
		}
		names = append(names, name)
	}
	sort.Strings(names)
	label := strings.Join(names, ", ")
	if len(names) > 1 {
		return "Shared · " + label
	}
	return label
}

type resourceView struct {
	host, runtime, storage resourceInventory
	day, week              resourceInventory
	services               map[int64]string
}

func newResourceView(samples resourceSamples, services []*store.Service, now time.Time) resourceView {
	view := resourceView{
		host:    indexResources(samples.host, now, resources.RuntimeFreshness),
		runtime: indexResources(samples.runtime, now, resources.RuntimeFreshness), storage: indexResources(samples.storage, now, 2*resources.StorageInterval),
		day:      indexResources(samples.day, now.Add(-24*time.Hour), time.Hour+resources.StorageInterval),
		week:     indexResources(samples.week, now.Add(-7*24*time.Hour), time.Hour+resources.StorageInterval),
		services: make(map[int64]string),
	}
	for _, svc := range services {
		view.services[svc.ID] = svc.Name
	}
	return view
}

func sizeAndGrowth(now, day, week resourceValue) map[string]resourceValue {
	return map[string]resourceValue{"bytes": now, "day": resourceChange(now, day), "week": resourceChange(now, week)}
}

func (v resourceView) storageFor(id int64) map[string]resourceValue {
	return sizeAndGrowth(v.storage.subtotal(id, "bytes"), v.day.subtotal(id, "bytes"), v.week.subtotal(id, "bytes"))
}

func (v resourceView) sourceTable(serviceID int64, logical bool) resourceTable {
	table := resourceTable{title: "Storage sources", first: "Source", context: "Type · ownership", columns: storageMetrics}
	metric := "bytes"
	if logical {
		table.title = "PostgreSQL logical sizes"
		table.columns = []resourceMetric{{"logical", "Logical size"}}
		metric = "logical"
	}
	for _, r := range v.storage.all {
		if logical != logicalResource(r.Kind) || (serviceID > 0 && !slices.Contains(r.Services, serviceID) && !(r.Kind == "inventory" && len(r.Services) == 0)) {
			continue
		}
		current := v.storage.one(r.Key, metric)
		values := map[string]resourceValue{"logical": current}
		if !logical {
			values = sizeAndGrowth(current, v.day.sourceBaseline(r), v.week.sourceBaseline(r))
		}
		table.rows = append(table.rows, resourceRow{name: r.Name, detail: sourceKind(r.Kind) + " · " + resourceOwners(r.Services, v.services), values: values})
	}
	return table
}

func (v resourceView) runtimeFor(id int64) map[string]resourceValue {
	values := make(map[string]resourceValue)
	for _, metric := range runtimeMetrics {
		values[metric.key] = v.runtime.subtotal(id, metric.key)
	}
	return values
}

func (v resourceView) containers(id int64) resourceTable {
	table := resourceTable{title: "Containers", first: "Container", context: "State", columns: runtimeMetrics}
	for _, r := range v.runtime.byService[id] {
		values := make(map[string]resourceValue)
		for _, metric := range runtimeMetrics {
			values[metric.key] = v.runtime.one(r.Key, metric.key)
		}
		state := r.State
		if v.runtime.stale {
			state += " (stale)"
		}
		table.rows = append(table.rows, resourceRow{name: r.Name, detail: state, values: values})
	}
	return table
}

func (s *Server) loadResourceView(ctx context.Context, now time.Time) (resourceView, error) {
	samples, err := s.resourceSamples(ctx, now)
	if err != nil {
		return resourceView{}, err
	}
	services, err := s.store.ListServices(ctx)
	return newResourceView(samples, services, now), err
}

type resourceDiskView struct {
	Path      string
	Status    string
	Available int64
	Total     int64
}

func (d resourceDiskView) Used() int64 {
	if d.Total <= 0 || d.Available >= d.Total {
		return 0
	}
	return d.Total - d.Available
}

func (d resourceDiskView) UsedPercent() float64 {
	if d.Total <= 0 {
		return 0
	}
	return 100 * float64(d.Used()) / float64(d.Total)
}

func (d resourceDiskView) PercentLabel() string {
	if d.Total <= 0 {
		return "Unavailable"
	}
	return fmt.Sprintf("%.1f%%", d.UsedPercent())
}

func (d resourceDiskView) Summary() string {
	if d.Total <= 0 {
		return "Disk space unavailable"
	}
	return fmt.Sprintf("%s used · %s free of %s",
		resources.FormatAmount("bytes", float64(d.Used())),
		resources.FormatAmount("bytes", float64(d.Available)),
		resources.FormatAmount("bytes", float64(d.Total)),
	)
}

func (s *Server) resourceDisks(ctx context.Context) ([]backup.DiskUsage, bool) {
	if s.backups != nil && s.backups.manager != nil {
		disks, err := s.backups.manager.Disks(ctx)
		if err != nil {
			log.Printf("resources: measure disks: %v", err)
			return nil, true
		}
		return disks, true
	}
	return backup.MeasureDisks([]string{"/"}, backup.DefaultDiskPolicy()), false
}

func toResourceDiskViews(disks []backup.DiskUsage) []resourceDiskView {
	out := make([]resourceDiskView, 0, len(disks))
	for _, d := range disks {
		out = append(out, resourceDiskView{
			Path:      d.Path,
			Status:    d.Status,
			Available: d.Available,
			Total:     d.Total,
		})
	}
	return out
}

type resourcesOverview struct {
	view                                     resourceView
	period                                   resourceRange
	hostSpec                                 string
	charts                                   []overviewChart
	disks                                    []resourceDiskView
	hostPolicy                               resources.HostAlertPolicy
	diskPolicy                               backup.DiskPolicy
	hasBackups                               bool
	alertsSaved                              bool
	sortParam, orderParam                    string
	services, sources, runtime, unattributed resourceTable
}

func (o resourcesOverview) rangeURL(rangeKey string) string {
	q := url.Values{}
	q.Set("range", rangeKey)
	if o.sortParam != "" {
		q.Set("sort", o.sortParam)
	}
	if o.orderParam != "" {
		q.Set("order", o.orderParam)
	}
	return "?" + q.Encode()
}

func (s *Server) handleResources(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	now := time.Now()
	rangeKey, window := resourceWindow(r.URL.Query().Get("range"))
	start := now.Add(-window)

	view, err := s.loadResourceView(ctx, now)
	if err != nil {
		http.Error(w, "Could not load resource inventory", http.StatusInternalServerError)
		return
	}
	hostHistory, err := s.store.ResourceChartHistory(ctx, "host", start, now, overviewChartBuckets(rangeKey), 0)
	if err != nil {
		http.Error(w, "Could not load machine resource history", http.StatusInternalServerError)
		return
	}
	hostPolicy, err := resources.LoadHostAlertPolicy(ctx, s.store)
	if err != nil {
		http.Error(w, "Could not load machine alert settings", http.StatusInternalServerError)
		return
	}
	disks, hasBackups := s.resourceDisks(ctx)
	diskPolicy := backup.DefaultDiskPolicy()
	if hasBackups {
		if p, err := s.backups.manager.DiskPolicy(ctx); err == nil {
			diskPolicy = p
		}
	}

	sortParam := r.URL.Query().Get("sort")
	orderParam := r.URL.Query().Get("order")
	rangeParam := ""
	if r.URL.Query().Get("range") != "" {
		rangeParam = rangeKey
	}

	data := resourcesOverview{
		view:        view,
		period:      resourceRange{key: rangeKey, startLabel: start.UTC().Format("02 Jan 15:04 MST"), endLabel: now.UTC().Format("02 Jan 15:04 MST")},
		hostSpec:    hostSpecSummary(view.host),
		charts:      buildOverviewCharts(hostHistory, view.host, hostPolicy, rangeKey, start, now),
		disks:       toResourceDiskViews(disks),
		hostPolicy:  hostPolicy,
		diskPolicy:  diskPolicy,
		hasBackups:  hasBackups,
		alertsSaved: r.URL.Query().Get("saved") == "alerts",
		sortParam:   sortParam,
		orderParam:  orderParam,
		sources:     view.sourceTable(-1, false),
		services:    resourceTable{title: "Storage by service", first: "Service", columns: storageMetrics},
		runtime:     resourceTable{title: "Runtime by service", first: "Service", columns: runtimeMetrics},
	}
	for id, name := range view.services {
		data.services.rows = append(data.services.rows, resourceRow{name: name, url: serviceResourcesURL(name), values: view.storageFor(id)})
		data.runtime.rows = append(data.runtime.rows, resourceRow{name: name, url: serviceResourcesURL(name), values: view.runtimeFor(id)})
	}
	if len(view.storage.byService[0]) > 0 {
		data.services.rows = append(data.services.rows, resourceRow{name: "Unattributed", values: view.storageFor(0)})
	}
	if len(view.runtime.byService[0]) > 0 {
		data.runtime.rows = append(data.runtime.rows, resourceRow{name: "Unattributed", values: view.runtimeFor(0)})
		data.unattributed = view.containers(0)
		data.unattributed.title = "Unattributed containers"
		data.unattributed.rangeKey = rangeParam
		data.unattributed.rank(sortParam, orderParam)
	}
	for _, table := range []*resourceTable{&data.services, &data.sources, &data.runtime} {
		table.rangeKey = rangeParam
		table.rank(sortParam, orderParam)
	}
	_ = resourcesPage(data, s.csrf(r)).Render(ctx, w)
}

func (s *Server) handleResourceAlerts(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid alert settings form", http.StatusBadRequest)
		return
	}
	parsePct := func(name string) (float64, error) {
		raw := strings.TrimSpace(r.PostForm.Get(name))
		if raw == "" {
			return 0, nil
		}
		return strconv.ParseFloat(raw, 64)
	}
	cpuWarn, err1 := parsePct("cpu_warning_percent")
	cpuCrit, err2 := parsePct("cpu_critical_percent")
	memWarn, err3 := parsePct("memory_warning_percent")
	memCrit, err4 := parsePct("memory_critical_percent")
	sustained, err5 := strconv.Atoi(strings.TrimSpace(r.PostForm.Get("sustained_minutes")))
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil || err5 != nil {
		http.Error(w, "Enter valid numeric thresholds for CPU, memory, and sustained duration.", http.StatusBadRequest)
		return
	}
	hostPolicy := resources.HostAlertPolicy{
		CPUWarningPercent:     cpuWarn,
		CPUCriticalPercent:    cpuCrit,
		MemoryWarningPercent:  memWarn,
		MemoryCriticalPercent: memCrit,
		SustainedMinutes:      sustained,
	}
	if err := resources.ValidateHostAlertPolicy(hostPolicy); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if s.backups != nil && s.backups.manager != nil {
		num := func(name string) (int64, error) {
			return strconv.ParseInt(strings.TrimSpace(r.PostForm.Get(name)), 10, 64)
		}
		wp, e1 := num("disk_warning_percent")
		wb, e2 := num("disk_warning_gib")
		cp, e3 := num("disk_critical_percent")
		cb, e4 := num("disk_critical_gib")
		if e1 != nil || e2 != nil || e3 != nil || e4 != nil {
			http.Error(w, "Enter valid integer thresholds for disk space.", http.StatusBadRequest)
			return
		}
		diskPolicy := backup.DiskPolicy{
			WarningPercent:  wp,
			WarningBytes:    wb * backup.GiB,
			CriticalPercent: cp,
			CriticalBytes:   cb * backup.GiB,
		}
		for _, line := range strings.Split(r.PostForm.Get("disk_paths"), "\n") {
			if path := strings.TrimSpace(line); path != "" {
				diskPolicy.Paths = append(diskPolicy.Paths, path)
			}
		}
		if err := s.backups.manager.SaveDiskPolicy(r.Context(), diskPolicy); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}

	if err := resources.SaveHostAlertPolicy(r.Context(), s.store, hostPolicy); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, "/resources?saved=alerts#alerts", http.StatusSeeOther)
}
