// Package platform is the core of NexusOps: it knows the projects, runs their
// pipelines, rolls out their versions and watches the result. It is used by the
// HTTP API in internal/api.
package platform

import (
	"errors"
	"time"

	"github.com/kasidit-wansudon/nexusops/internal/deploy/strategy"
	"github.com/kasidit-wansudon/nexusops/internal/pipeline/runner"
)

// Errors that callers may want to tell apart.
var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("conflict")
	ErrInvalid  = errors.New("invalid request")
	ErrDenied   = errors.New("not allowed")
)

// Deployment states.
const (
	DeployRunning    = "deploying"
	DeployActive     = "active"
	DeployFailed     = "failed"
	DeploySuperseded = "superseded"
	DeployStopped    = "stopped"
)

// Health of an active deployment.
const (
	HealthUnknown  = "unknown"
	HealthHealthy  = "healthy"
	HealthDegraded = "degraded"
	HealthDown     = "down"
)

// StatusQueued is a pipeline run that waits for a free slot. The other states
// are those of the runner package.
const StatusQueued = runner.StatusPending

// User may sign in. The ID is "<provider>:<login>", or "admin" for the account
// that belongs to the admin key.
type User struct {
	ID         string     `json:"id"`
	Provider   string     `json:"provider"`
	Login      string     `json:"login"`
	ExternalID string     `json:"external_id,omitempty"` // set at the first sign-in
	Name       string     `json:"name"`
	Email      string     `json:"email"`
	AvatarURL  string     `json:"avatar_url"`
	Role       string     `json:"role"` // applies to all projects
	CreatedAt  time.Time  `json:"created_at"`
	LastActive *time.Time `json:"last_active"`
}

// Project is a service that NexusOps builds and deploys. The ID is its name.
type Project struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Description string            `json:"description"`
	Repository  string            `json:"repository"`
	Branch      string            `json:"branch"`
	TeamID      string            `json:"team_id"`
	Members     map[string]string `json:"members"` // user ID -> role in this project
	CreatedBy   string            `json:"created_by"`
	CreatedAt   time.Time         `json:"created_at"`
	UpdatedAt   time.Time         `json:"updated_at"`
}

// Spec says how a service is run.
type Spec struct {
	Provider       string            `json:"provider"`
	Strategy       string            `json:"strategy"`
	Replicas       int               `json:"replicas"`
	Port           int               `json:"port"`
	HealthPath     string            `json:"health_path"` // empty: an open port is enough
	HealthInterval string            `json:"health_interval"`
	HealthTimeout  string            `json:"health_timeout"`
	HealthRetries  int               `json:"health_retries"`
	CPU            string            `json:"cpu"`
	Memory         string            `json:"memory"`
	Env            map[string]string `json:"env,omitempty"` // may use ${NAME} of the project's variables
}

// Health is the last result of watching a deployment.
type Health struct {
	Status    string     `json:"status"`
	Ready     int        `json:"ready"`
	Message   string     `json:"message,omitempty"`
	CheckedAt *time.Time `json:"checked_at"`
	CPU       float64    `json:"cpu"` // cores, all replicas together
	Memory    float64    `json:"memory"`
}

// Deployment is one version of a service in one environment.
type Deployment struct {
	ID          string             `json:"id"`
	ProjectID   string             `json:"project_id"`
	Environment string             `json:"environment"`
	Version     int                `json:"version"` // counts per project and environment
	Image       string             `json:"image"`
	Spec        Spec               `json:"spec"`
	Status      string             `json:"status"`
	Error       string             `json:"error,omitempty"`
	DeployedBy  string             `json:"deployed_by"`
	RunID       string             `json:"run_id,omitempty"`      // pipeline run that built the image
	RollbackOf  string             `json:"rollback_of,omitempty"` // deployment whose image this one brings back
	URL         string             `json:"url"`
	Replicas    []strategy.Replica `json:"replicas"`
	Health      Health             `json:"health"`
	StartedAt   time.Time          `json:"started_at"`
	FinishedAt  *time.Time         `json:"finished_at"`
	ExpiresAt   *time.Time         `json:"expires_at,omitempty"` // previews only
	// Interrupted: the server died while this version was being replaced, and it
	// has not been seen in full size since.
	Interrupted bool `json:"interrupted,omitempty"`
}

// Run is one execution of a pipeline.
type Run struct {
	ID            string              `json:"id"`
	ProjectID     string              `json:"project_id"`
	Number        int                 `json:"number"`
	Status        string              `json:"status"`
	Error         string              `json:"error,omitempty"`
	Event         string              `json:"event"` // push, pull_request or manual
	PullRequest   int                 `json:"pull_request,omitempty"`
	TargetBranch  string              `json:"target_branch,omitempty"`
	Branch        string              `json:"branch"`
	Commit        string              `json:"commit"`
	CommitMessage string              `json:"commit_message"`
	TriggeredBy   string              `json:"triggered_by"`
	Config        string              `json:"config,omitempty"`
	OwnConfig     bool                `json:"own_config"` // the file came with the request, not from the repository
	Image         string              `json:"image,omitempty"`
	DeploymentID  string              `json:"deployment_id,omitempty"`
	WaitsFor      string              `json:"waits_for,omitempty"` // environment whose rollout has to end before the image is deployed
	Steps         []runner.StepResult `json:"steps"`
	CreatedAt     time.Time           `json:"created_at"`
	StartedAt     *time.Time          `json:"started_at"`
	FinishedAt    *time.Time          `json:"finished_at"`

	closed bool // the pull request was closed after this run had started
}

// Ended reports whether the run has a final state.
func (r *Run) Ended() bool {
	return r.Status != StatusQueued && r.Status != runner.StatusRunning
}

// NotifySettings says which events are sent to the notification channels.
type NotifySettings struct {
	DeploySuccess   bool `json:"deploy_success"`
	DeployFailure   bool `json:"deploy_failure"`
	PipelineSuccess bool `json:"pipeline_success"`
	PipelineFailure bool `json:"pipeline_failure"`
}

// Actor is who a request comes from.
type Actor struct {
	UserID string
	// Scope and Projects limit an API key: empty means everything the user may do.
	Scope   []string
	Project string
}
