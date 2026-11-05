package domain

import "time"

type Batch struct {
	ID               string    `json:"id"`
	DatasetVersionID string    `json:"dataset_version_id"`
	ProfileID        string    `json:"profile_id"`
	SelectedCaseIDs  []string  `json:"selected_case_ids"`
	CreatedAt        time.Time `json:"created_at"`
}
type BatchItem struct{ BatchID, CaseID, TaskID, AttemptID string }
