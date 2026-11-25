package service

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"agentcontrolplane/internal/analysis"
	"agentcontrolplane/internal/artifacts"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/evaluation"
	"agentcontrolplane/internal/store"
	"agentcontrolplane/internal/trace"
	"github.com/jackc/pgx/v5"
)

type atifCall struct {
	ID   string `json:"tool_call_id"`
	Name string `json:"function_name"`
}
type atifNames struct {
	ID      string `json:"trajectory_id"`
	Session string `json:"session_id"`
	Steps   []struct {
		Calls []atifCall `json:"tool_calls"`
		Step  int64      `json:"step_id"`
	} `json:"steps"`
	Children []atifNames `json:"subagent_trajectories"`
}
type callAddress struct {
	trajectory string
	step       int64
	call       string
}

func (t *atifNames) collect(out map[callAddress]string) {
	id := t.ID
	if id == "" {
		id = t.Session
	}
	for _, step := range t.Steps {
		for _, call := range step.Calls {
			if publicType.MatchString(call.Name) && domain.RedactBadCaseText(call.Name) == call.Name {
				out[callAddress{id, step.Step, call.ID}] = call.Name
			}
		}
	}
	for n := range t.Children {
		t.Children[n].collect(out)
	}
}

func (s *Service) toolNames(ctx context.Context, st *store.Store, rev domain.TraceRevision) (map[callAddress]string, error) {
	a, dep, err := st.ArtifactV2(ctx, rev.ArtifactID)
	if err != nil {
		return nil, err
	}
	if a.Role != "atif" || a.SHA256 != rev.ArtifactSHA256 || a.Owner.ID != rev.AttemptID || a.Owner.Kind != "attempt" || dep != s.deployment() || a.Size > domain.MaxRawTraceBytes {
		return nil, nil
	}
	root, err := trace.OwnerRoot(s.DataRoot, dep, a.Owner)
	if err != nil {
		return nil, err
	}
	f, err := artifacts.OpenPublished(root, a)
	if err != nil {
		return nil, nil
	}
	defer f.Close()
	var t atifNames
	if json.NewDecoder(f).Decode(&t) != nil {
		return nil, nil
	}
	out := map[callAddress]string{}
	t.collect(out)
	return out, nil
}

func (s *Service) analysisTraceFacts(ctx context.Context, tx pgx.Tx, i evaluation.AssessmentItem, cut time.Time, base analysis.Fact, emit func(analysis.Fact) error) error {
	selected := map[string]bool{}
	for _, m := range i.Metrics {
		for _, score := range m.Scores {
			if score.TargetRef != nil && domain.ValidID(score.TargetRef.TraceRevisionID) {
				selected[score.TargetRef.TraceRevisionID] = true
			}
		}
	}
	var ids []string
	for id := range selected {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	rows, err := tx.Query(ctx, `WITH visible AS (SELECT id,attempt_id,artifact_id,artifact_sha256,coverage,created_at FROM trace_revisions WHERE attempt_id=$1 AND created_at<=$2)
 SELECT id,attempt_id,artifact_id,artifact_sha256,coverage FROM visible WHERE id=ANY($3::uuid[]) OR id=(SELECT id FROM visible ORDER BY created_at DESC,id DESC LIMIT 1) ORDER BY created_at,id`, i.AttemptID, cut, ids)
	if err != nil {
		return err
	}
	revs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.TraceRevision, error) {
		var r domain.TraceRevision
		err := row.Scan(&r.ID, &r.AttemptID, &r.ArtifactID, &r.ArtifactSHA256, &r.Coverage)
		return r, err
	})
	if err != nil {
		return err
	}
	if len(revs) == 0 {
		base.Kind = "coverage"
		base.Label = "trace"
		base.Value = "no sealed trace revision at cutoff"
		return emit(base)
	}
	st := store.New(tx)
	for _, rev := range revs {
		f := base
		f.Trace = rev.ID
		f.SHA = rev.ArtifactSHA256
		f.Kind = "coverage"
		f.Label = "trace"
		f.Value = rev.Coverage
		if err = emit(f); err != nil {
			return err
		}
		names, err := s.toolNames(ctx, st, rev)
		if err != nil {
			return err
		}
		var after int64 = -1
		for {
			nodes, err := st.TraceNodes(ctx, rev.ID, after, 200, "", 0, false)
			if err != nil {
				return err
			}
			for _, n := range nodes {
				f.Kind = "node"
				f.Node = n.NodeKey
				f.Label = n.TargetKind
				f.Value = fmt.Sprintf("step %d · %s · marked_error=%t", n.StepID, n.TargetKind, n.Error)
				if n.TargetKind == "tool_call" {
					var ref domain.TargetRef
					if json.Unmarshal(n.TargetRef, &ref) == nil {
						if name := names[callAddress{ref.TrajectoryID, n.StepID, ref.CallID}]; name != "" {
							f.Value += " · " + name
						}
					}
				}
				if err = emit(f); err != nil {
					return err
				}
				after = n.NodeOrder
			}
			if len(nodes) < 200 {
				break
			}
		}
	}
	return nil
}
