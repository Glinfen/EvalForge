package store

import (
	"agentcontrolplane/internal/domain"
	"context"
	"encoding/json"
)

func (s *Store) InsertBatch(ctx context.Context, b domain.Batch) error {
	ids, err := json.Marshal(b.SelectedCaseIDs)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `INSERT INTO evaluation_batches(id,dataset_version_id,profile_id,selected_case_ids) VALUES($1,$2,$3,$4)`, b.ID, b.DatasetVersionID, b.ProfileID, ids)
	return err
}
func (s *Store) InsertBatchItem(ctx context.Context, i domain.BatchItem) error {
	tag, err := s.db.Exec(ctx, `INSERT INTO batch_items(batch_id,case_id,task_id,attempt_id) SELECT $1,$2,$3,$4 FROM tasks t JOIN evaluation_batches b ON b.id=$1 WHERE t.id=$3 AND t.case_id=$2 AND t.dataset_version_id=b.dataset_version_id AND t.profile_id=b.profile_id AND b.selected_case_ids ? $2`, i.BatchID, i.CaseID, i.TaskID, i.AttemptID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrConflict
	}
	return nil
}

func (s *Store) Batch(ctx context.Context, id string) (domain.Batch, error) {
	var b domain.Batch
	var raw []byte
	err := s.db.QueryRow(ctx, `SELECT id,dataset_version_id,profile_id,selected_case_ids,created_at FROM evaluation_batches WHERE id=$1`, id).
		Scan(&b.ID, &b.DatasetVersionID, &b.ProfileID, &raw, &b.CreatedAt)
	if err == nil {
		err = json.Unmarshal(raw, &b.SelectedCaseIDs)
	}
	return b, err
}

type BatchAttempt struct {
	CaseID, InputSHA256 string
	Attempt             domain.Attempt
}

// Join the immutable batch_item Attempt, never the Task's latest Attempt.
func (s *Store) BatchAttempts(ctx context.Context, id string) ([]BatchAttempt, error) {
	rows, err := s.db.Query(ctx, `SELECT i.case_id,t.input_sha256,a.id,a.task_id,a.ordinal,a.state,a.verdict,a.error_category,a.result_json
	 FROM batch_items i JOIN tasks t ON t.id=i.task_id JOIN attempts a ON a.id=i.attempt_id AND a.task_id=i.task_id
	 WHERE i.batch_id=$1 ORDER BY i.case_id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []BatchAttempt{}
	for rows.Next() {
		var r BatchAttempt
		a := &r.Attempt
		if err = rows.Scan(&r.CaseID, &r.InputSHA256, &a.ID, &a.TaskID, &a.Ordinal, &a.State, &a.Verdict, &a.ErrorCategory, &a.Result); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
