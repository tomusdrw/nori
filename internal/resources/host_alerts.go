package resources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"nori/internal/store"
)

const hostAlertSetting = "host_resource_alerts"

// HostAlertPolicy controls host CPU and memory warning/critical notifications.
// A zero percentage disables the corresponding threshold.
type HostAlertPolicy struct {
	CPUWarningPercent     float64 `json:"cpu_warning_percent"`
	CPUCriticalPercent    float64 `json:"cpu_critical_percent"`
	MemoryWarningPercent  float64 `json:"memory_warning_percent"`
	MemoryCriticalPercent float64 `json:"memory_critical_percent"`
	SustainedMinutes      int     `json:"sustained_minutes"`
}

// DefaultHostAlertPolicy returns sensible default warning and critical levels
// for host CPU and memory monitoring.
func DefaultHostAlertPolicy() HostAlertPolicy {
	return HostAlertPolicy{
		CPUWarningPercent:     80,
		CPUCriticalPercent:    95,
		MemoryWarningPercent:  80,
		MemoryCriticalPercent: 95,
		SustainedMinutes:      3,
	}
}

// ValidateHostAlertPolicy checks host alert threshold bounds and ordering.
func ValidateHostAlertPolicy(p HostAlertPolicy) error {
	for _, field := range []struct {
		name  string
		value float64
	}{
		{"CPU warning threshold", p.CPUWarningPercent},
		{"CPU critical threshold", p.CPUCriticalPercent},
		{"memory warning threshold", p.MemoryWarningPercent},
		{"memory critical threshold", p.MemoryCriticalPercent},
	} {
		if math.IsNaN(field.value) || math.IsInf(field.value, 0) || field.value < 0 || field.value > 100 {
			return fmt.Errorf("%s must be between 0 and 100", field.name)
		}
	}
	if p.CPUWarningPercent > 0 && p.CPUCriticalPercent > 0 && p.CPUCriticalPercent < p.CPUWarningPercent {
		return errors.New("CPU critical threshold must be at least the warning threshold")
	}
	if p.MemoryWarningPercent > 0 && p.MemoryCriticalPercent > 0 && p.MemoryCriticalPercent < p.MemoryWarningPercent {
		return errors.New("memory critical threshold must be at least the warning threshold")
	}
	if p.SustainedMinutes < 1 || p.SustainedMinutes > 60 {
		return errors.New("sustained duration must be between 1 and 60 minutes")
	}
	return nil
}

// LoadHostAlertPolicy reads the stored host alert thresholds, defaulting when unset.
func LoadHostAlertPolicy(ctx context.Context, st *store.Store) (HostAlertPolicy, error) {
	p := DefaultHostAlertPolicy()
	raw, err := st.GetSetting(ctx, hostAlertSetting)
	if errors.Is(err, store.ErrNotFound) || raw == "" {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return DefaultHostAlertPolicy(), err
	}
	if p.SustainedMinutes <= 0 {
		p.SustainedMinutes = DefaultHostAlertPolicy().SustainedMinutes
	}
	return p, nil
}

// SaveHostAlertPolicy validates and persists host alert thresholds.
func SaveHostAlertPolicy(ctx context.Context, st *store.Store, p HostAlertPolicy) error {
	if err := ValidateHostAlertPolicy(p); err != nil {
		return err
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return st.SetSetting(ctx, hostAlertSetting, string(raw))
}

// HostMetricLevel classifies a percentage value against warning and critical limits.
func HostMetricLevel(value, warning, critical float64) string {
	if critical > 0 && value >= critical {
		return "critical"
	}
	if warning > 0 && value >= warning {
		return "warning"
	}
	return "healthy"
}

func alertRank(state string) int {
	switch state {
	case "warning":
		return 1
	case "critical":
		return 2
	default:
		return 0
	}
}

type hostMetricStreak struct {
	warn int
	crit int
}

func (m *Monitor) checkHostAlerts(ctx context.Context, snap store.ResourceSnapshot) error {
	policy, err := LoadHostAlertPolicy(ctx, m.store)
	if err != nil {
		return err
	}
	var host store.ResourceReading
	found := false
	for _, r := range snap.Readings {
		if r.Kind == "host" && r.State != "unavailable" {
			host = r
			found = true
			break
		}
	}
	if !found {
		return nil
	}

	at := snap.At.UTC()
	if at.IsZero() {
		at = time.Now().UTC()
	}
	need := max(policy.SustainedMinutes, 1)

	var errs error
	for _, spec := range []struct {
		key    string
		label  string
		warn   float64
		crit   float64
		detail string
	}{
		{
			key:   "cpu",
			label: "host CPU",
			warn:  policy.CPUWarningPercent,
			crit:  policy.CPUCriticalPercent,
		},
		{
			key:    "memory_percent",
			label:  "host memory",
			warn:   policy.MemoryWarningPercent,
			crit:   policy.MemoryCriticalPercent,
			detail: hostMemoryDetail(host.Values),
		},
	} {
		val, ok := host.Values[spec.key]
		if !ok || math.IsNaN(val) || math.IsInf(val, 0) {
			continue
		}
		level := HostMetricLevel(val, spec.warn, spec.crit)

		m.hostAlertMu.Lock()
		if m.hostStreak == nil {
			m.hostStreak = make(map[string]hostMetricStreak)
		}
		streak := m.hostStreak[spec.key]
		switch level {
		case "critical":
			streak.warn++
			streak.crit++
		case "warning":
			streak.warn++
			streak.crit = 0
		default:
			streak.warn = 0
			streak.crit = 0
		}
		m.hostStreak[spec.key] = streak
		m.hostAlertMu.Unlock()

		var target string
		switch {
		case streak.crit >= need:
			target = "critical"
		case streak.warn >= need:
			target = "warning"
		case level == "healthy":
			target = "healthy"
		default:
			// Threshold crossed, but not yet sustained long enough to alert.
			continue
		}

		settingKey := "host_resource_alert:" + spec.key
		raw, err := m.store.GetSetting(ctx, settingKey)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			errs = errors.Join(errs, err)
			continue
		}
		prevState, ts, _ := strings.Cut(raw, ":")
		lastSent, _ := time.Parse(time.RFC3339, ts)

		prevRank := alertRank(prevState)
		targetRank := alertRank(target)

		if target == "healthy" {
			if prevRank == 0 {
				continue
			}
			msg := formatHostRecoveryMessage(spec.label, val, spec.detail, spec.warn, spec.crit)
			if err := m.notify(ctx, msg, "/resources"); err != nil {
				errs = errors.Join(errs, err)
				continue
			}
			if err := m.store.SetSetting(ctx, settingKey, "healthy:"+at.Format(time.RFC3339)); err != nil {
				errs = errors.Join(errs, err)
			}
			continue
		}

		shouldSend := targetRank > prevRank || at.Sub(lastSent) >= 24*time.Hour
		if !shouldSend {
			continue
		}
		threshold := spec.warn
		if target == "critical" {
			threshold = spec.crit
		}
		msg := formatHostAlertMessage(spec.label, target, val, spec.detail, threshold, need)
		if err := m.notify(ctx, msg, "/resources"); err != nil {
			errs = errors.Join(errs, err)
			continue
		}
		if err := m.store.SetSetting(ctx, settingKey, target+":"+at.Format(time.RFC3339)); err != nil {
			errs = errors.Join(errs, err)
		}
	}
	return errs
}

func hostMemoryDetail(values map[string]float64) string {
	used, okUsed := values["memory"]
	total, okTotal := values["memory_total"]
	if !okUsed || !okTotal || total <= 0 {
		return ""
	}
	return fmt.Sprintf("%s of %s", FormatAmount("memory", used), FormatAmount("memory", total))
}

func formatHostAlertMessage(label, level string, value float64, detail string, threshold float64, sustained int) string {
	extra := ""
	if detail != "" {
		extra = " (" + detail + ")"
	}
	return fmt.Sprintf("Nori %s %s: %s%s (threshold %.0f%% for %dm).", label, level, FormatAmount("percent", value), extra, threshold, sustained)
}

func formatHostRecoveryMessage(label string, value float64, detail string, warn, crit float64) string {
	extra := ""
	if detail != "" {
		extra = " (" + detail + ")"
	}
	limit := warn
	if limit <= 0 {
		limit = crit
	}
	if limit > 0 {
		return fmt.Sprintf("Nori %s recovered: %s%s (below %.0f%%).", label, FormatAmount("percent", value), extra, limit)
	}
	return fmt.Sprintf("Nori %s recovered: %s%s.", label, FormatAmount("percent", value), extra)
}
