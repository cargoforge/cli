package api

import "time"

// The API's shapes the CLI reads: only the fields it uses.

type Project struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
	// ExpiresAt is set for a sandbox: when it's deleted.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// ParkedBy is "owner" or "system" (archived for being idle) while the
	// project is parked; IdleArchiveAt is when idle archiving will park it,
	// set once the owner has been warned.
	ParkedBy      *string    `json:"parked_by,omitempty"`
	IdleArchiveAt *time.Time `json:"idle_archive_at,omitempty"`
	// PreferredRegion is the region the project was created in, if any.
	PreferredRegion *string `json:"preferred_region,omitempty"`
	// Stateless is a project that keeps no data (docs/stateless.md).
	Stateless bool `json:"stateless,omitempty"`
}

type Deployment struct {
	ID             string    `json:"id"`
	ProjectID      string    `json:"project_id"`
	Version        int       `json:"version"`
	Status         string    `json:"status"`
	DesiredState   string    `json:"desired_state"`
	ActualState    string    `json:"actual_state"`
	LastError      *string   `json:"last_error"`
	DegradedReason *string   `json:"degraded_reason"`
	LastFailure    *string   `json:"last_failure"`
	CreatedAt      time.Time `json:"created_at"`
	RollbackOf     *int      `json:"rollback_of_version"`
	CanRollBack    bool      `json:"can_roll_back"`
	// DataLoad is where a fork's or a moved app's data is, before its first
	// start (docs/data-loads.md): waiting, ready, loading, done or failed.
	DataLoad *string `json:"data_load,omitempty"`
	// ScanGate is set in a project that blocks vulnerable images
	// (docs/scan-gate.md): State is waiting, passed or blocked.
	ScanGate *ScanGate `json:"scan_gate,omitempty"`
	// ImagePathNotices names paths an image keeps data in that no volume
	// covers, so it isn't kept (docs/stateless.md). Empty while the
	// image_volume_notice flag is off.
	ImagePathNotices []string `json:"image_path_notices,omitempty"`
	// BuildCache is what a build said about the project's build cache
	// (docs/build-cache.md). Nil while the shared_build_cache flag is off.
	BuildCache *BuildCache `json:"build_cache,omitempty"`
}

// BuildCache is Deployment.build_cache: each built service's use of the
// cache, and how many of all the steps came from it.
type BuildCache struct {
	Services    map[string]BuildCacheService `json:"services"`
	Steps       int                          `json:"steps"`
	CachedSteps int                          `json:"cached_steps"`
}

type BuildCacheService struct {
	Cache string `json:"cache"`
	Steps []struct {
		Step   string `json:"step"`
		Cached bool   `json:"cached"`
	} `json:"steps"`
	Notes []string `json:"notes"`
}

// ExecRun is a command run in a sandbox (POST /projects/{id}/exec).
type ExecRun struct {
	ID         string  `json:"id"`
	Service    string  `json:"service"`
	Status     string  `json:"status"`
	Finished   bool    `json:"finished"`
	ExitCode   *int    `json:"exit_code"`
	Error      *string `json:"error"`
	Output     string  `json:"output"`
	NextOffset int     `json:"next_offset"`
	Truncated  bool    `json:"output_truncated"`
}

// Settled is whether the deployment has stopped changing on its own (the
// same states the MCP server's wait_for_deployment waits for).
func (d Deployment) Settled() bool {
	switch d.ActualState {
	case "running", "failed", "degraded", "stopped", "paused":
		return true
	}
	return d.Status == "failed"
}

// Problem is the deployment's error, if it has one.
func (d Deployment) Problem() string {
	for _, s := range []*string{d.LastError, d.DegradedReason, d.LastFailure} {
		if s != nil && *s != "" {
			return *s
		}
	}
	return ""
}

type Endpoint struct {
	ServiceName   string `json:"service_name"`
	Hostname      string `json:"hostname"`
	ContainerPort int    `json:"container_port"`
	Protocol      string `json:"protocol"`
	Ready         bool   `json:"ready"`
	Starting      bool   `json:"starting"`
	// Paths and headers that go to another service (x-cargoforge.routes).
	Routes []Route `json:"routes,omitempty"`
}

type Route struct {
	Path    string            `json:"path"`
	Headers map[string]string `json:"headers"`
	To      string            `json:"to"`
}

// URL is the endpoint's public address: every endpoint is served over
// HTTPS (Protocol is the compose port's, tcp or udp, not the address's).
func (e Endpoint) URL() string {
	return "https://" + e.Hostname
}

type Validation struct {
	Valid   bool     `json:"valid"`
	Errors  []string `json:"errors"`
	Notices []string `json:"notices"`
	// Compared with the live version; nil before the first deploy or on an
	// older server.
	Changes *ComposeChanges `json:"changes"`
	// Every problem with where it is in the file, and what the file would
	// cost to run (backend docs/validate.md). Nil while the server's
	// validate_all_problems flag is off, and on an older server.
	Problems []ComposeProblem `json:"problems,omitempty"`
	Estimate *ComposeEstimate `json:"estimate,omitempty"`
	// Each image's known vulnerabilities. Nil while the server's scan_gate
	// flag is off, and on an older server.
	ImageScans []ImageScan `json:"image_scans,omitempty"`
}

// ImageScan is one service's image, scanned for known vulnerabilities.
type ImageScan struct {
	Service string  `json:"service"`
	Image   string  `json:"image"`
	Scope   string  `json:"scope"`
	State   string  `json:"state"` // scanned, pending or unscanned
	Reason  *string `json:"reason"`
	// Fixable ones per severity, and "unfixed".
	Counts          map[string]int       `json:"counts"`
	Vulnerabilities []ImageVulnerability `json:"vulnerabilities"`
	ScannedAt       *time.Time           `json:"scanned_at"`
}

type ImageVulnerability struct {
	ID        string  `json:"id"`
	Severity  string  `json:"severity"`
	Score     float64 `json:"score"`
	Summary   string  `json:"summary"`
	Package   string  `json:"package"`
	Installed string  `json:"installed"`
	Fixed     string  `json:"fixed"`
}

// ScanGate is whether a version's images may run in its project.
type ScanGate struct {
	State  string  `json:"state"`
	Block  string  `json:"block"`
	Notice *string `json:"notice"`
}

// ComposeProblem is one problem validate found: Path is dotted
// (services.web.ports), empty for the file or project as a whole.
type ComposeProblem struct {
	Path    *string `json:"path"`
	Code    string  `json:"code"`
	Message string  `json:"message"`
}

// ComposeEstimate is what a valid file would cost to run, in US cents.
type ComposeEstimate struct {
	Currency               string         `json:"currency"`
	CPUCores               float64        `json:"cpu_cores"`
	MemoryMB               int            `json:"memory_mb"`
	StorageGB              float64        `json:"storage_gb"`
	PerHourCents           float64        `json:"per_hour_cents"`
	PerMonthCents          int            `json:"per_month_cents"`
	PerMonthBreakdownCents map[string]int `json:"per_month_breakdown_cents"`
	Note                   string         `json:"note"`
}

// ComposeChanges is what a new compose file changes for the data of the
// version that's live (backend app/services/compose/changes.py).
type ComposeChanges struct {
	AgainstVersion  int      `json:"against_version"`
	ServicesAdded   []string `json:"services_added"`
	ServicesRemoved []string `json:"services_removed"`
	VolumeWarnings  []string `json:"volume_warnings"`
}

type ComposeRead struct {
	SubmittedYAML *string `json:"submitted_yaml"`
	ProcessedSpec *struct {
		Services []struct {
			Name string `json:"name"`
		} `json:"services"`
	} `json:"processed_spec"`
}

type EnvVar struct {
	Key       string    `json:"key"`
	UpdatedAt time.Time `json:"updated_at"`
}

type CronRun struct {
	ID          string     `json:"id"`
	Trigger     string     `json:"trigger"`
	Status      string     `json:"status"`
	StartedAt   *time.Time `json:"started_at"`
	FinishedAt  *time.Time `json:"finished_at"`
	ExitCode    *int       `json:"exit_code"`
	Error       *string    `json:"error"`
	Logs        *string    `json:"logs"`
	CreatedAt   time.Time  `json:"created_at"`
	ScheduledAt time.Time  `json:"scheduled_for"`
}

type CronJob struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	ProjectID   *string    `json:"project_id"`
	ProjectName *string    `json:"project_name"`
	Schedule    string     `json:"schedule"`
	Timezone    string     `json:"timezone"`
	Enabled     bool       `json:"enabled"`
	NextRunAt   *time.Time `json:"next_run_at"`
	LastResult  *string    `json:"last_result"`
	LastRun     *CronRun   `json:"last_run"`
}

type LoginStarted struct {
	DeviceCode      string    `json:"device_code"`
	UserCode        string    `json:"user_code"`
	VerificationURL string    `json:"verification_url"`
	ExpiresAt       time.Time `json:"expires_at"`
	Interval        int       `json:"interval"`
}

type LoginToken struct {
	Status    string     `json:"status"`
	Token     string     `json:"token"`
	TokenID   string     `json:"token_id"`
	Scope     string     `json:"scope"`
	ExpiresAt *time.Time `json:"expires_at"`
	Email     string     `json:"email"`
}

type User struct {
	Email string `json:"email"`
}

type BuildUpload struct {
	UploadID  string `json:"upload_id"`
	UploadURL string `json:"upload_url"`
	MaxBytes  int64  `json:"max_bytes"`
}

type LogsJob struct {
	JobID  string            `json:"job_id"`
	Status string            `json:"status"`
	Logs   map[string]string `json:"logs"`
	Error  *string           `json:"error"`
}

type StreamOpened struct {
	ID      string `json:"id"`
	Token   string `json:"token"`
	Service string `json:"service"`
}

// Failure is something that failed and can still be opened with a shell
// (docs/shell-at-failure.md).
type Failure struct {
	ID        string  `json:"id"`
	Kind      string  `json:"kind"`
	Name      string  `json:"name"`
	Title     string  `json:"title"`
	Error     *string `json:"error"`
	ExpiresAt *string `json:"expires_at"`
}

type ShellOpened struct {
	ID          string `json:"id"`
	Token       string `json:"token"`
	Service     string `json:"service"`
	AsRoot      bool   `json:"as_root"`
	ConnectPath string `json:"connect_path"`
}
