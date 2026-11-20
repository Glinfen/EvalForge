package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"agentcontrolplane/internal/artifacts"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/evaluation"
	"agentcontrolplane/internal/store"
	"agentcontrolplane/internal/trace"
)

func (s *Service) attemptPerformance(ctx context.Context, st *store.Store, i evaluation.AssessmentItem, cut time.Time) (*evaluation.AttemptPerformance, error) {
	p, err := st.Performance(ctx, i.AttemptID, cut)
	if err != nil {
		return nil, err
	}
	// Execution phases come from the original trial even when task.pass selects a replay.
	kind, id := "attempt", i.AttemptID
	selected := i.Metric("task.pass")
	for {
		aID, err := st.VerifierArtifactID(ctx, kind, id)
		if err != nil {
			return nil, err
		}
		if aID != "" {
			a, deployment, err := st.ArtifactV2(ctx, aID)
			if err != nil {
				return nil, err
			}
			root, err := trace.OwnerRoot(s.DataRoot, deployment, a.Owner)
			if err != nil {
				return nil, err
			}
			f, err := artifacts.OpenPublished(root, a)
			if err != nil && !errors.Is(err, artifacts.ErrNotFound) && !errors.Is(err, artifacts.ErrCorrupt) && !errors.Is(err, artifacts.ErrUnsafe) {
				return nil, err
			}
			if err == nil {
				data, readErr := io.ReadAll(io.LimitReader(f, domain.MaxProtocolBytes+1))
				f.Close()
				if readErr != nil {
					return nil, readErr
				}
				var v evaluation.VerifierRecord
				if len(data) <= domain.MaxProtocolBytes && json.Unmarshal(data, &v) == nil {
					if kind == "attempt" {
						p.StageEvidence = a.SHA256
						for k, d := range v.Measurements {
							if d >= 0 {
								p.Stages[k] = d
							}
						}
					}
					if v.Rewards != nil && (kind == "grade" || selected.GradeID == selected.DefaultGradeID) {
						p.Rewards = *v.Rewards
						p.RewardEvidence = a.SHA256
					}
				}
			}
		}
		if kind == "grade" || selected.GradeID == "" || selected.GradeID == selected.DefaultGradeID {
			break
		}
		kind, id = "grade", selected.GradeID
	}
	return p, nil
}
