package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"

	"agentcontrolplane/internal/artifacts"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/store"
	traceingest "agentcontrolplane/internal/trace"
	"github.com/jackc/pgx/v5"
)

func (s *Service) CollectLiveEvidence(ctx context.Context, e runner.ExecutionV2) error {
	if e.Run.Owner.Kind == "grade" {
		return nil
	}
	root, err := traceingest.OwnerRoot(s.DataRoot, e.Attempt.DeploymentID, e.Run.Owner)
	if err != nil {
		return err
	}
	return (traceingest.Importer{Pool: s.Pool, Root: root}).PlatformSpool(ctx, e.Attempt.ID, false)
}

func (s *Service) TraceEvents(ctx context.Context, id string, after int64, limit int) (domain.TracePage, error) {
	id, err := normalizeID(id)
	if err != nil {
		return domain.TracePage{}, err
	}
	if after < 0 || limit < 1 || limit > 500 {
		return domain.TracePage{}, problem(422, "invalid_input", "invalid event cursor or limit")
	}
	tx, err := store.BeginRead(ctx, s.Pool)
	if err != nil {
		return domain.TracePage{}, translate(err)
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	out, err := store.New(tx).TraceEvents(ctx, id, after, limit)
	if errors.Is(err, store.ErrTracePayloadUnavailable) {
		return domain.TracePage{}, problem(409, "evidence_unavailable", "original event payload is unavailable; reimport the source evidence")
	}
	return out, translate(err)
}
func (s *Service) TraceRevisions(ctx context.Context, id, include string) ([]domain.ListedTraceRevision, error) {
	id, err := normalizeID(id)
	if err != nil {
		return nil, err
	}
	if include != "" {
		include, err = normalizeID(include)
		if err != nil {
			return nil, err
		}
	}
	a, err := store.New(s.Pool).Attempt(ctx, id)
	if err != nil {
		return nil, translate(err)
	}
	if a.ProtocolMajor != 2 {
		return nil, problem(404, "not_found", "resource not found")
	}
	out, err := store.New(s.Pool).TraceRevisions(ctx, id, include)
	return out, translate(err)
}

func (s *Service) TraceNode(ctx context.Context, revision, key string) (domain.TraceNode, error) {
	id, err := normalizeID(revision)
	if err != nil {
		return domain.TraceNode{}, err
	}
	if !domain.SHA256Pattern.MatchString(key) {
		return domain.TraceNode{}, problem(422, "invalid_input", "invalid node key")
	}
	n, err := store.New(s.Pool).TraceNode(ctx, id, key)
	return n, translate(err)
}

type NodeQuery struct {
	Cursor, Kind string
	Step         int64
	Errors       bool
	Limit        int
}

func (s *Service) TraceNodes(ctx context.Context, id string, in NodeQuery) (out domain.TraceNodePage, err error) {
	id, err = normalizeID(id)
	if err != nil {
		return out, err
	}
	if in.Limit < 1 || in.Limit > 500 || in.Step < 0 || !domain.OneOf(in.Kind, "", "step", "tool_call", "model_call", "guardrail_event") {
		return out, problem(422, "invalid_input", "invalid node filter")
	}
	scope := fmt.Sprintf("%s/%s/%d/%t", id, in.Kind, in.Step, in.Errors)
	type cursor struct {
		Scope string `json:"scope"`
		After int64  `json:"after"`
	}
	after := int64(-1)
	if in.Cursor != "" {
		raw, e := base64.RawURLEncoding.DecodeString(in.Cursor)
		var c cursor
		if e != nil || len(raw) > 1024 || domain.DecodeStrict(raw, &c) != nil || c.Scope != scope || c.After < 0 {
			return out, problem(400, "invalid_cursor", "cursor does not match filters")
		}
		after = c.After
	}
	out.Items, err = store.New(s.Pool).TraceNodes(ctx, id, after, in.Limit+1, in.Kind, in.Step, in.Errors)
	if err != nil {
		return out, translate(err)
	}
	if len(out.Items) > in.Limit {
		out.HasMore = true
		out.Items = out.Items[:in.Limit]
		raw, _ := json.Marshal(cursor{scope, out.Items[len(out.Items)-1].NodeOrder})
		out.NextCursor = base64.RawURLEncoding.EncodeToString(raw)
	}
	return out, nil
}
func (s *Service) ArtifactV2(ctx context.Context, id string) (artifacts.Download, error) {
	id, err := normalizeID(id)
	if err != nil {
		return artifacts.Download{}, err
	}
	a, deployment, err := store.New(s.Pool).ArtifactV2(ctx, id)
	if err != nil {
		return artifacts.Download{}, translate(err)
	}
	root, err := traceingest.OwnerRoot(s.DataRoot, deployment, a.Owner)
	if err == nil {
		var out artifacts.Download
		out, err = artifacts.OpenPublished(root, a)
		if err == nil {
			return out, nil
		}
	}
	if errors.Is(err, artifacts.ErrNotFound) {
		return artifacts.Download{}, problem(404, "artifact_unavailable", "published evidence is missing")
	}
	if errors.Is(err, artifacts.ErrLimit) {
		return artifacts.Download{}, problem(413, "artifact_limit", "artifact exceeds quota")
	}
	return artifacts.Download{}, problem(409, "artifact_unavailable", "published evidence failed verification")
}

func (s *Service) collectEvidence(ctx context.Context, e runner.ExecutionV2, r runner.ResultV2) (runner.ResultV2, error) {
	var stopped bool
	if err := s.Pool.QueryRow(ctx, `SELECT resources_stopped_at IS NOT NULL FROM execution_sessions WHERE owner_kind='attempt' AND owner_id=$1`, e.Attempt.ID).Scan(&stopped); err != nil {
		return r, err
	}
	if !stopped {
		return r, errors.New("evidence publication requires stopped resources")
	}
	root, err := traceingest.OwnerRoot(s.DataRoot, e.Attempt.DeploymentID, e.Run.Owner)
	if err != nil {
		return r, err
	}
	published, coverage, err := (traceingest.Importer{Pool: s.Pool, Root: root}).ImportClosed(ctx, e.Attempt.ID)
	if err != nil {
		if !errors.Is(err, artifacts.ErrNotFound) && !errors.Is(err, artifacts.ErrUnsafe) && !errors.Is(err, artifacts.ErrCorrupt) && !errors.Is(err, artifacts.ErrLimit) && !errors.Is(err, store.ErrTraceBatch) && !errors.Is(err, store.ErrConflict) {
			return r, err
		}
		coverage = "gapped"
		r.Collection.State = "error"
		r.Collection.Error = &runner.ProtocolErrorV2{Category: "collection_error", Stage: "collecting", Message: "evidence publication or collection validation failed"}
		if err = store.New(s.Pool).CollectionStatus(ctx, e.Attempt.ID, "error", coverage, "evidence_unavailable"); err != nil {
			return r, err
		}
	} else if coverage != "complete" && r.Collection.State == "complete" {
		r.Collection.State = "partial"
	}
	r.ArtifactManifest = published
	if r.ArtifactManifest == nil {
		r.ArtifactManifest = []domain.ArtifactV2{}
	}
	r.Collection.TraceCompleteness = coverage
	r.Collection.TotalBytes = 0
	for _, a := range published {
		r.Collection.TotalBytes += a.Size
	}
	return runner.SealResultV2(r, e.Run)
}

// A late conversion can publish a new revision via ImportClosed without editing
// the immutable execution result. Read-side collection status is authoritative.
func collectionView(ctx context.Context, st *store.Store, id string, v *AttemptV2View) error {
	state, coverage, err := st.CollectionView(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err == nil {
		v.CollectionState = state
		v.TraceCompleteness = coverage
	}
	return err
}
