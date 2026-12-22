package web

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"nori/internal/notify"
)

func strconvItoa(i int) string {
	return strconv.Itoa(i)
}

// Channels reports which notification channels are configured for this
// process via environment variables. Configuration happens at startup, so
// the settings page treats it as read-only status.
type Channels struct {
	Twilio   bool
	Telegram bool
}

// has reports whether the named notify.Channel is configured.
func (c Channels) has(channel string) bool {
	switch channel {
	case notify.ChannelTwilio:
		return c.Twilio
	case notify.ChannelTelegram:
		return c.Telegram
	}
	return false
}

// parseRoutingForm reads the notification checkboxes for the configured
// channels. Unchecked checkboxes do not submit values, so an absent value
// means off. Only configured channels get a table entry, so a channel that
// is configured via environment later on starts with every event enabled
// (see notify.Routing.Allowed).
func parseRoutingForm(channels Channels, form url.Values) notify.Routing {
	routing := notify.Routing{}
	for _, ch := range notify.Channels {
		if !channels.has(ch) {
			continue
		}
		entry := make(map[notify.EventKind]bool, len(notify.Kinds))
		for _, kind := range notify.Kinds {
			entry[kind] = form.Get("notify_"+ch+"_"+string(kind)) == "1"
		}
		routing[ch] = entry
	}
	return routing
}

type ServiceFormData struct {
	Description        string
	IconURL            string
	Group              string
	GroupSuggestions   []string
	Name               string
	WatchedImage       string
	Policy             string
	CronExpr           string
	DeployScript       string
	EnvFile            string
	HealthURL          string
	ConfigVersion      int64
	ReloadURL          string
	IsSelf             bool
	ManualScript       bool
	DeploymentMode     string
	TemplateConfig     string
	TemplateConfigMode string
	TemplateForm       TemplateFormData
	TemplateError      string
	TemplatePreview    string

	PublishEnabled       bool
	PublishContainerPort int
	PublishPort          int
	PublishRequireAuth   bool
	PublishPoolEnabled   bool
	PublishPoolRange     string
	PublishNetwork       string
	PublishStatus        string
}

func (f ServiceFormData) HasOrganization() bool {
	return strings.TrimSpace(f.Group) != "" || strings.TrimSpace(f.IconURL) != "" || strings.TrimSpace(f.Description) != ""
}

func (f ServiceFormData) OrganizationSummary() string {
	group := strings.TrimSpace(f.Group)
	if group == "" {
		group = "Ungrouped"
	}
	var extra []string
	if strings.TrimSpace(f.IconURL) != "" {
		extra = append(extra, "icon")
	}
	if strings.TrimSpace(f.Description) != "" {
		extra = append(extra, "description")
	}
	if len(extra) == 0 {
		return group
	}
	return group + " · " + strings.Join(extra, ", ")
}

func (f ServiceFormData) HasNetworkingOrHealth() bool {
	if f.IsSelf {
		return strings.TrimSpace(f.HealthURL) != ""
	}
	return f.PublishEnabled || strings.TrimSpace(f.HealthURL) != ""
}

func (f ServiceFormData) NetworkingSummary() string {
	var parts []string
	if !f.IsSelf && f.PublishEnabled {
		if f.PublishPort > 0 {
			parts = append(parts, fmt.Sprintf("Port :%d", f.PublishPort))
		} else {
			parts = append(parts, "Published HTTP")
		}
		if f.PublishRequireAuth {
			parts = append(parts, "auth")
		}
	}
	if strings.TrimSpace(f.HealthURL) != "" {
		parts = append(parts, "Health probe")
	}
	if len(parts) == 0 {
		return "Not configured"
	}
	return strings.Join(parts, " · ")
}

type ServiceDetailData struct {
	ManuallyStopped bool
	Service         ServiceFormData
	State           string
	Running         string
	Latest          string
	RunningFor      string
	LastDeploy      string
	UpdateAvail     bool
	PublishURL      string
	PublishStatus   string
	Containers      []ContainerView
	Deployments     []DeploymentView
	Previous        rollbackAction
	RollbackActive  bool
}

type ContainerView struct {
	Name  string
	Image string
	State string
}

type DeploymentView struct {
	ID           int64
	Trigger      string
	TargetDigest string
	Rollback     rollbackAction
	RollbackOf   int64
	Status       string
	StartedAt    string
}
