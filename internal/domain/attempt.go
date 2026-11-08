package domain

import (
	"encoding/json"
	"time"
)

type State string

const (
	Queued          State = "queued"
	Running         State = "running"
	Cancelling      State = "cancelling"
	CleanupRequired State = "cleanup_required"
	Succeeded       State = "succeeded"
	Failed          State = "failed"
	TimedOut        State = "timed_out"
	Cancelled       State = "cancelled"
)

func (s State) Terminal() bool {
	return s == Succeeded || s == Failed || s == TimedOut || s == Cancelled
}

type Verdict string

const (
	Passed     Verdict = "passed"
	TestFailed Verdict = "failed"
	Error      Verdict = "error"
	NotRun     Verdict = "not_run"
)

type Attempt struct {
	ProtocolMajor     int             `json:"-"`
	ID                string          `json:"id"`
	DeploymentID      string          `json:"deployment_id"`
	LaunchRequestedAt *time.Time      `json:"launch_requested_at"`
	TaskID            string          `json:"task_id"`
	Ordinal           int             `json:"ordinal"`
	RiverJobID        *int64          `json:"river_job_id"`
	State             State           `json:"state"`
	Verdict           Verdict         `json:"verdict"`
	ErrorCategory     *string         `json:"error_category"`
	CancelRequestedAt *time.Time      `json:"cancel_requested_at"`
	StartedAt         *time.Time      `json:"started_at"`
	FinishedAt        *time.Time      `json:"finished_at"`
	Result            json.RawMessage `json:"result"`
	ArtifactManifest  json.RawMessage `json:"artifact_manifest"`
}
