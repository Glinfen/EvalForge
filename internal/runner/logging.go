package runner

import "log/slog"

func logControl(action string, e Execution, container string) {
	var jobID any
	if e.Attempt.RiverJobID != nil {
		jobID = *e.Attempt.RiverJobID
	}
	slog.Info("runner control", "action", action, "task_id", e.Task.ID, "attempt_id", e.Attempt.ID, "job_id", jobID, "container", container)
}
