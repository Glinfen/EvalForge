package runner

import (
	"agentcontrolplane/internal/domain"
	"errors"
)

// FakeV2 is pure and creates no process, files or external resources. Replaying
// a delivery after transaction rollback produces the same result fingerprint.
// It models execution only: no scores/trace/artifact coverage is fabricated.
type FakeV2 struct{}

func (FakeV2) Result(run RunV2, cancelled bool) (ResultV2, error) {
	if err := run.Validate(); err != nil {
		return ResultV2{}, err
	}
	if run.Snapshot.SourceKind != "fake" || run.Snapshot.Config.AgentKind != "fake" {
		return ResultV2{}, errors.New("fake executor rejects real input")
	}
	zero := 0
	r := ResultV2{ProtocolVersion: domain.ProtocolV2, Owner: run.Owner, AttemptID: run.AttemptID, SampleID: run.SampleID, InputSHA256: run.InputSHA256, ActualVersions: run.RequiredVersions,
		AgentExecution: &AgentExecutionV2{State: domain.Succeeded, ExitCode: &zero}, InitialEvaluation: EvaluationV2{GradeRunID: run.InitialGradeID, State: domain.Succeeded, Scores: []domain.Score{}},
		Collection: CollectionV2{State: "complete", TraceCompleteness: "unavailable", ResourcesStopped: true, Sources: []TraceSourceV2{}}, ArtifactManifest: []domain.ArtifactV2{}}
	if cancelled {
		cause := &ProtocolErrorV2{Category: "user_cancelled", Stage: "cleanup", Message: "fake execution cancelled"}
		r.AgentExecution.State = domain.Cancelled
		r.AgentExecution.ExitCode = nil
		r.AgentExecution.Error = cause
		r.InitialEvaluation.State = domain.Cancelled
		r.InitialEvaluation.Error = cause
	}
	raw, err := domain.CanonicalJSON(r)
	if err != nil {
		return r, err
	}
	r.ResultSHA256, err = ResultHashV2(raw)
	if err != nil {
		return r, err
	}
	return r, r.Validate(run)
}
