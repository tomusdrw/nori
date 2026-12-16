package store

import "time"

type Policy string

const (
	PolicyImmediate Policy = "immediate"
	PolicyManual    Policy = "manual"
	PolicyScheduled Policy = "scheduled"
)

type DeploymentMode string

const (
	DeploymentModeCustom          DeploymentMode = "custom"
	DeploymentModeManualScript    DeploymentMode = "manual_script"
	DeploymentModeSingleContainer DeploymentMode = "single_container"
	DeploymentModePostgres        DeploymentMode = "postgres"
)

type Service struct {
	ID                   int64
	Description          string `json:"description"`
	IconURL              string `json:"icon_url"`
	Group                string `json:"group"`
	Name                 string
	WatchedImage         string
	Policy               Policy
	CronExpr             string
	DeployScript         string
	RollbackActive       bool `json:"rollback_active"`
	ManuallyStopped      bool `json:"manually_stopped"`
	IsSelf               bool
	HealthURL            string
	DeploymentMode       DeploymentMode
	TemplateConfig       string
	ConfigVersion        int64 `json:"config_version"`
	PublishEnabled       bool  `json:"publish_enabled"`
	PublishContainerPort int   `json:"publish_container_port"`
	PublishPort          *int  `json:"publish_port"`
	PublishRequireAuth   bool  `json:"publish_require_auth"`
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

type EnvVar struct {
	ID        int64
	ServiceID int64
	Key       string
	Value     string
	IsSecret  bool
}

// TemplateState records non-secret state that must survive managed template
// deployments. The database identity fingerprint is created only after a
// database has initialized successfully; it is never an environment secret.
type TemplateState struct {
	ServiceID                   int64
	DatabaseIdentityFingerprint string
	UpdatedAt                   time.Time
}

type Deployment struct {
	ID           int64
	ServiceID    int64
	Trigger      string
	TargetDigest string
	TargetImage  string `json:"target_image,omitempty"`
	RollbackOf   int64  `json:"rollback_of,omitempty"`
	Status       string
	StartedAt    time.Time
	FinishedAt   *time.Time
	Log          string
}
