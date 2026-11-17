package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"agentcontrolplane/internal/artifacts"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/store"
	traceingest "agentcontrolplane/internal/trace"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type BadCaseInput struct {
	AttemptID       string               `json:"attempt_id" format:"uuid"`
	AssessmentID    string               `json:"assessment_id,omitempty" format:"uuid"`
	TraceRevisionID string               `json:"trace_revision_id,omitempty" format:"uuid"`
	NodeKey         string               `json:"node_key,omitempty" pattern:"^[0-9a-f]{64}$"`
	ScoreID         string               `json:"score_id,omitempty" format:"uuid"`
	Evidence        []domain.EvidenceRef `json:"evidence,omitempty" maxItems:"20"`
	Status          string               `json:"status,omitempty" enum:"open,triaged,resolved" default:"open"`
	Category        string               `json:"category" enum:"environment_integration,agent_behavior,tool,verifier,observation_missing,unknown"`
	Notes           string               `json:"notes,omitempty" maxLength:"4000"`
}
type BadCasePatch struct {
	ExpectedRevisionID string  `json:"expected_revision_id" format:"uuid"`
	Status             *string `json:"status,omitempty" enum:"open,triaged,resolved"`
	Category           *string `json:"category,omitempty" enum:"environment_integration,agent_behavior,tool,verifier,observation_missing,unknown"`
	Notes              *string `json:"notes,omitempty" maxLength:"4000"`
}
type BadCaseCreated struct {
	ID         string `json:"id"`
	RevisionID string `json:"revision_id"`
	URL        string `json:"url"`
}
type BadCaseCreatedResponse = AcceptedResponse[BadCaseCreated]
type BadCaseTarget struct {
	NodeKey   string `json:"node_key"`
	Kind      string `json:"kind"`
	StepID    int64  `json:"step_id"`
	NodeOrder int64  `json:"node_order"`
}
type BadCaseSource struct {
	ExperimentID     string         `json:"experiment_id"`
	SampleID         string         `json:"sample_id"`
	AttemptID        string         `json:"attempt_id"`
	DatasetVersionID string         `json:"dataset_version_id"`
	CaseID           string         `json:"case_id"`
	ProfileID        string         `json:"profile_id"`
	SourceKind       string         `json:"source_kind"`
	InputSHA256      string         `json:"input_sha256"`
	AssessmentID     string         `json:"assessment_id,omitempty"`
	AssessmentSHA256 string         `json:"assessment_manifest_sha256,omitempty"`
	TraceRevisionID  string         `json:"trace_revision_id,omitempty"`
	TraceSHA256      string         `json:"trace_artifact_sha256,omitempty"`
	Target           *BadCaseTarget `json:"target,omitempty"`
	ScoreID          string         `json:"score_id,omitempty"`
	GradeRunID       string         `json:"grade_run_id,omitempty"`
}
type BadCaseEvidence struct {
	Kind         string `json:"kind"`
	ID           string `json:"id"`
	SHA256       string `json:"sha256"`
	Availability string `json:"availability" enum:"available,unavailable"`
	Reason       string `json:"reason"`
	URL          string `json:"url,omitempty"`
}
type BadCaseRevisionView struct {
	ID         string                   `json:"id"`
	ParentID   *string                  `json:"parent_revision_id"`
	CreatedAt  time.Time                `json:"created_at"`
	Annotation domain.BadCaseAnnotation `json:"annotation"`
	Legacy     bool                     `json:"legacy"`
}
type BadCaseView struct {
	RegressionSets    []store.RegressionUse `json:"regression_sets"`
	ID                string                `json:"id"`
	CurrentRevisionID string                `json:"current_revision_id"`
	Revision          BadCaseRevisionView   `json:"revision"`
	Source            BadCaseSource         `json:"source"`
	Evidence          []BadCaseEvidence     `json:"evidence"`
	EvidenceCheckedAt time.Time             `json:"evidence_checked_at"`
	Links             map[string]string     `json:"links"`
}
type BadCaseExport struct {
	SchemaVersion    string              `json:"schema_version"`
	RedactionVersion string              `json:"redaction_version"`
	ExportedAt       time.Time           `json:"exported_at"`
	BadCaseID        string              `json:"bad_case_id"`
	Revision         BadCaseRevisionView `json:"revision"`
	Source           BadCaseSource       `json:"source"`
	Evidence         []BadCaseEvidence   `json:"evidence"`
	Links            map[string]string   `json:"links"`
}
type BadCaseListItem struct {
	ID           string    `json:"id"`
	RevisionID   string    `json:"revision_id"`
	ExperimentID string    `json:"experiment_id"`
	SampleID     string    `json:"sample_id"`
	AttemptID    string    `json:"attempt_id"`
	SourceKind   string    `json:"source_kind"`
	Status       string    `json:"status"`
	Category     string    `json:"category"`
	Notes        string    `json:"notes"`
	UpdatedAt    time.Time `json:"updated_at"`
}
type BadCasePage struct {
	Items      []BadCaseListItem `json:"items"`
	NextCursor string            `json:"next_cursor,omitempty"`
}
type BadCaseRevisionPage struct {
	Items      []BadCaseRevisionView `json:"items"`
	NextCursor string                `json:"next_cursor,omitempty"`
}
type BadCaseQuery struct {
	Status, Category, ExperimentID, SampleID, SourceKind, Cursor string
	Limit                                                        int
}

func optionalID(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}
func stringID(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}
func badCaseNotesValid(v string) bool {
	return utf8.RuneCountInString(v) <= 4000 && strings.IndexFunc(v, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' }) < 0
}
func badCaseNotes(v string, private ...string) string {
	v = domain.RedactBadCaseText(v, private...)
	runes := []rune(v)
	if len(runes) > 4000 {
		v = string(runes[:3988]) + " [TRUNCATED]"
	}
	return v
}
func badCaseEvidenceValid(r domain.EvidenceRef) bool {
	if !domain.SHA256Pattern.MatchString(r.SHA256) || len(r.Pointer) > 512 || strings.IndexFunc(r.Pointer, unicode.IsControl) >= 0 {
		return false
	}
	switch r.Kind {
	case "artifact", "input_manifest":
		return domain.ValidID(r.ID)
	case "event":
		n, e := strconv.ParseInt(r.ID, 10, 64)
		return e == nil && n > 0 && strconv.FormatInt(n, 10) == r.ID
	case "error":
		return len(r.ID) > 0 && len(r.ID) <= 256
	}
	return false
}
func normalizeBadCase(in BadCaseInput) (BadCaseInput, error) {
	if in.Status == "" {
		in.Status = "open"
	}
	if !domain.ValidID(in.AttemptID) || !domain.BadCaseStatus(in.Status) || !domain.BadCaseCategory(in.Category) || !badCaseNotesValid(in.Notes) || len(in.Evidence) > 20 {
		return in, problem(422, "invalid_input", "invalid case source or annotation")
	}
	for _, id := range []string{in.AssessmentID, in.TraceRevisionID, in.ScoreID} {
		if id != "" && !domain.ValidID(id) {
			return in, problem(422, "invalid_input", "invalid source identifier")
		}
	}
	if in.NodeKey != "" && (!domain.SHA256Pattern.MatchString(in.NodeKey) || in.TraceRevisionID == "") {
		return in, problem(422, "invalid_input", "node requires a fixed trace revision")
	}
	in.Evidence = append([]domain.EvidenceRef{}, in.Evidence...)
	for _, r := range in.Evidence {
		if !badCaseEvidenceValid(r) {
			return in, problem(422, "invalid_evidence", "invalid evidence reference")
		}
	}
	sort.Slice(in.Evidence, func(i, j int) bool {
		a, _ := domain.CanonicalJSON(in.Evidence[i])
		b, _ := domain.CanonicalJSON(in.Evidence[j])
		return string(a) < string(b)
	})
	return in, nil
}
func badCaseBindingError(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return problem(422, "source_mismatch", "source must belong to the selected attempt and assessment")
	}
	return err
}
func badCaseCreated(r domain.BadCaseRevision) BadCaseCreated {
	return BadCaseCreated{ID: r.BadCaseID, RevisionID: r.ID, URL: "/api/v2/bad-cases/" + r.BadCaseID + "?revision_id=" + r.ID}
}

func (s *Service) CreateBadCase(ctx context.Context, key string, in BadCaseInput) (BadCaseCreatedResponse, error) {
	in, err := normalizeBadCase(in)
	if err != nil {
		return BadCaseCreatedResponse{}, err
	}
	return idempotent(s, ctx, "POST /api/v2/bad-cases", key, in, func(tx pgx.Tx) (BadCaseCreated, error) {
		st := store.New(tx)
		r := domain.BadCaseRevision{ID: uuid.NewString(), BadCaseID: uuid.NewString(), AttemptID: in.AttemptID, AssessmentID: optionalID(in.AssessmentID), TraceRevisionID: optionalID(in.TraceRevisionID), NodeKey: optionalID(in.NodeKey), ScoreID: optionalID(in.ScoreID), Evidence: append([]domain.EvidenceRef{}, in.Evidence...)}
		if r.ScoreID != nil {
			score, err := st.BadCaseScore(ctx, *r.ScoreID, r.AttemptID)
			if err != nil {
				return BadCaseCreated{}, badCaseBindingError(err)
			}
			if score.TargetKind != "attempt" {
				if score.TargetRef == nil {
					return BadCaseCreated{}, problem(422, "source_mismatch", "score has no stable target")
				}
				if r.TraceRevisionID != nil && *r.TraceRevisionID != score.TargetRef.TraceRevisionID || r.NodeKey != nil && *r.NodeKey != score.TargetKey {
					return BadCaseCreated{}, problem(422, "source_mismatch", "score and selected node differ")
				}
				r.TraceRevisionID = optionalID(score.TargetRef.TraceRevisionID)
				r.NodeKey = optionalID(score.TargetKey)
			}
			if len(r.Evidence) == 0 {
				r.Evidence = append(r.Evidence, score.Evidence...)
			}
		}
		source, private, err := s.badCaseSource(ctx, st, r, true)
		if err != nil {
			return BadCaseCreated{}, badCaseBindingError(err)
		}
		if r.TraceRevisionID != nil {
			trace, err := st.BadCaseTrace(ctx, *r.TraceRevisionID, r.AttemptID)
			if err != nil {
				return BadCaseCreated{}, badCaseBindingError(err)
			}
			r.Evidence = append(r.Evidence, domain.EvidenceRef{Kind: "artifact", ID: trace.ArtifactID, SHA256: trace.ArtifactSHA256})
		}
		if len(r.Evidence) == 0 {
			ref, err := st.BadCaseInputEvidence(ctx, r.AttemptID)
			if err != nil {
				return BadCaseCreated{}, badCaseBindingError(err)
			}
			r.Evidence = append(r.Evidence, ref)
		}
		seen := map[string]bool{}
		refs := []domain.EvidenceRef{}
		for _, ref := range r.Evidence {
			if !badCaseEvidenceValid(ref) {
				return BadCaseCreated{}, problem(422, "invalid_evidence", "unsupported evidence reference")
			}
			bound, err := st.BadCaseEvidenceBound(ctx, r.AttemptID, stringID(r.ScoreID), ref)
			if err != nil {
				return BadCaseCreated{}, err
			}
			if !bound {
				return BadCaseCreated{}, problem(422, "source_mismatch", "evidence does not belong to selected source")
			}
			raw, _ := domain.CanonicalJSON(ref)
			if !seen[string(raw)] {
				refs = append(refs, ref)
				seen[string(raw)] = true
			}
		}
		if len(refs) > 20 {
			return BadCaseCreated{}, problem(422, "evidence_limit", "case supports at most 20 evidence references")
		}
		r.Evidence = refs
		r.Annotation, err = domain.CanonicalJSON(domain.BadCaseAnnotation{SchemaVersion: domain.BadCaseSchema, Status: in.Status, Category: in.Category, Notes: badCaseNotes(in.Notes, private...)})
		if err != nil {
			return BadCaseCreated{}, err
		}
		if err = st.InsertBadCase(ctx, r.BadCaseID, source.SampleID, in.Status); err != nil {
			return BadCaseCreated{}, err
		}
		r, err = st.AppendBadCaseRevision(ctx, r, in.Status)
		return badCaseCreated(r), err
	})
}

func (s *Service) ReviseBadCase(ctx context.Context, id, key string, in BadCasePatch) (BadCaseCreatedResponse, error) {
	if !domain.ValidID(id) || !domain.ValidID(in.ExpectedRevisionID) || in.Status == nil && in.Category == nil && in.Notes == nil || in.Status != nil && !domain.BadCaseStatus(*in.Status) || in.Category != nil && !domain.BadCaseCategory(*in.Category) || in.Notes != nil && !badCaseNotesValid(*in.Notes) {
		return BadCaseCreatedResponse{}, problem(422, "invalid_input", "revision and at least one valid annotation field are required")
	}
	return idempotent(s, ctx, "PATCH /api/v2/bad-cases/"+id, key, in, func(tx pgx.Tx) (BadCaseCreated, error) {
		st := store.New(tx)
		c, err := st.BadCase(ctx, id, true)
		if err != nil {
			return BadCaseCreated{}, err
		}
		if stringID(c.CurrentRevisionID) != in.ExpectedRevisionID {
			return BadCaseCreated{}, problem(409, "revision_conflict", "case has changed; reload its current revision")
		}
		r, err := st.BadCaseRevision(ctx, id, in.ExpectedRevisionID)
		if err != nil {
			return BadCaseCreated{}, err
		}
		_, private, err := s.badCaseSource(ctx, st, r, true)
		if err != nil {
			return BadCaseCreated{}, badCaseBindingError(err)
		}
		annotation := badCaseAnnotation(r, private...)
		if annotation.SchemaVersion == "legacy" {
			annotation.Status = c.Status
			for _, ref := range r.Evidence {
				bound, err := st.BadCaseEvidenceBound(ctx, r.AttemptID, stringID(r.ScoreID), ref)
				if err != nil {
					return BadCaseCreated{}, err
				}
				if !badCaseEvidenceValid(ref) || !bound {
					return BadCaseCreated{}, problem(422, "source_mismatch", "legacy evidence cannot be verified; preserve the old case and save a new source")
				}
			}
		}
		if in.Status != nil {
			annotation.Status = *in.Status
		}
		if in.Category != nil {
			annotation.Category = *in.Category
		}
		if in.Notes != nil {
			annotation.Notes = badCaseNotes(*in.Notes, private...)
		}
		if !domain.BadCaseStatus(annotation.Status) {
			return BadCaseCreated{}, problem(422, "invalid_input", "legacy state requires an explicit supported status")
		}
		annotation.SchemaVersion = domain.BadCaseSchema
		r.ParentID = optionalID(r.ID)
		r.ID = uuid.NewString()
		r.Annotation, err = domain.CanonicalJSON(annotation)
		if err != nil {
			return BadCaseCreated{}, err
		}
		r, err = st.AppendBadCaseRevision(ctx, r, annotation.Status)
		if errors.Is(err, store.ErrBadCaseVersion) {
			err = problem(409, "revision_conflict", "case has changed; reload its current revision")
		}
		return badCaseCreated(r), err
	})
}

func badCaseAnnotation(r domain.BadCaseRevision, private ...string) domain.BadCaseAnnotation {
	var a domain.BadCaseAnnotation
	if json.Unmarshal(r.Annotation, &a) != nil || a.SchemaVersion != domain.BadCaseSchema {
		// Legacy rows did not snapshot status. Never borrow the mutable head's
		// status for a historical revision or expose untyped annotation content.
		return domain.BadCaseAnnotation{SchemaVersion: "legacy", Status: "unknown", Category: "unknown", Notes: ""}
	}
	a.Notes = badCaseNotes(a.Notes, private...)
	return a
}
func (s *Service) badCaseSource(ctx context.Context, st *store.Store, r domain.BadCaseRevision, validateSelection bool) (v BadCaseSource, private []string, err error) {
	a, err := st.Attempt(ctx, r.AttemptID)
	if err != nil {
		return v, nil, err
	}
	if a.ProtocolMajor != 2 {
		return v, nil, problem(422, "source_mismatch", "bad case requires a v2 attempt")
	}
	t, err := st.Task(ctx, a.TaskID)
	if err != nil {
		return v, nil, err
	}
	e, err := st.SampleExperiment(ctx, t.ID)
	if err != nil {
		return v, nil, err
	}
	var snap domain.SnapshotV2
	if err = json.Unmarshal(t.InputSnapshot, &snap); err != nil {
		return v, nil, err
	}
	private = []string{s.DataRoot, snap.Config.CredentialRef}
	v = BadCaseSource{ExperimentID: e.ID, SampleID: t.ID, AttemptID: a.ID, DatasetVersionID: t.DatasetVersionID, CaseID: t.CaseID, ProfileID: t.ProfileID, SourceKind: e.SourceKind, InputSHA256: t.InputSHA256, AssessmentID: stringID(r.AssessmentID), TraceRevisionID: stringID(r.TraceRevisionID), ScoreID: stringID(r.ScoreID)}
	if r.AssessmentID != nil {
		selectedScore := ""
		if validateSelection {
			selectedScore = stringID(r.ScoreID)
		}
		v.AssessmentSHA256, err = st.BadCaseAssessment(ctx, *r.AssessmentID, r.AttemptID, selectedScore)
		if err != nil {
			return v, nil, err
		}
	}
	if r.TraceRevisionID != nil {
		trace, err := st.BadCaseTrace(ctx, *r.TraceRevisionID, r.AttemptID)
		if err != nil {
			return v, nil, err
		}
		v.TraceSHA256 = trace.ArtifactSHA256
	}
	if r.NodeKey != nil {
		if r.TraceRevisionID == nil {
			return v, nil, problem(422, "source_mismatch", "node has no trace")
		}
		n, err := st.TraceNode(ctx, *r.TraceRevisionID, *r.NodeKey)
		if err != nil {
			return v, nil, err
		}
		v.Target = &BadCaseTarget{NodeKey: n.NodeKey, Kind: n.TargetKind, StepID: n.StepID, NodeOrder: n.NodeOrder}
	}
	if r.ScoreID != nil {
		score, err := st.BadCaseScore(ctx, *r.ScoreID, r.AttemptID)
		if err != nil {
			return v, nil, err
		}
		v.GradeRunID = score.GradeRunID
		if validateSelection && score.TargetKind != "attempt" && (score.TargetRef == nil || stringID(r.TraceRevisionID) != score.TargetRef.TraceRevisionID || stringID(r.NodeKey) != score.TargetKey) {
			return v, nil, problem(422, "source_mismatch", "score requires its original trace node")
		}
	}
	return v, private, nil
}

func (s *Service) BadCase(ctx context.Context, id, revision string) (BadCaseView, error) {
	var v BadCaseView
	if !domain.ValidID(id) || revision != "" && !domain.ValidID(revision) {
		return v, problem(422, "invalid_input", "invalid case or revision")
	}
	tx, err := store.BeginRead(ctx, s.Pool)
	if err != nil {
		return v, translate(err)
	}
	defer tx.Rollback(context.Background())
	st := store.New(tx)
	c, err := st.BadCase(ctx, id, false)
	if err != nil {
		return v, translate(err)
	}
	if c.CurrentRevisionID == nil {
		return v, problem(404, "not_found", "case has no published revision")
	}
	if revision == "" {
		revision = *c.CurrentRevisionID
	}
	r, err := st.BadCaseRevision(ctx, id, revision)
	if err != nil {
		return v, translate(err)
	}
	source, private, err := s.badCaseSource(ctx, st, r, false)
	if err != nil {
		return v, translate(err)
	}
	annotation := badCaseAnnotation(r, private...)
	v = BadCaseView{ID: id, CurrentRevisionID: *c.CurrentRevisionID, Revision: BadCaseRevisionView{ID: r.ID, ParentID: r.ParentID, CreatedAt: r.CreatedAt, Annotation: annotation, Legacy: annotation.SchemaVersion != domain.BadCaseSchema}, Source: source, Evidence: []BadCaseEvidence{}, Links: badCaseLinks(source)}
	// All DB facts come from one snapshot. File availability is a separate
	// checked-at observation; bytes/log contents never enter this JSON response.
	cache := map[string]BadCaseEvidence{}
	remaining := domain.MaxRunBytes
	for _, ref := range r.Evidence {
		key := ref.Kind + "/" + ref.ID + "/" + ref.SHA256
		e, ok := cache[key]
		if !ok {
			e, err = s.badCaseEvidence(ctx, st, r, ref, &remaining)
			if err != nil {
				return BadCaseView{}, translate(err)
			}
			cache[key] = e
		}
		v.Evidence = append(v.Evidence, e)
	}
	v.EvidenceCheckedAt = time.Now().UTC()
	v.RegressionSets, err = st.BadCaseRegressionUses(ctx, id, revision)
	return v, translate(err)
}
func badCaseLinks(v BadCaseSource) map[string]string {
	links := map[string]string{"attempt": "/api/v2/attempts/" + v.AttemptID, "experiment": "/api/v2/experiments/" + v.ExperimentID}
	if v.AssessmentID != "" {
		links["assessment"] = "/api/v2/assessments/" + v.AssessmentID
	}
	if v.TraceRevisionID != "" {
		links["trace"] = "/api/v2/trace-revisions/" + v.TraceRevisionID + "/nodes"
		if v.Target != nil {
			links["trace"] += fmt.Sprintf("?step=%d", v.Target.StepID)
		}
	}
	if v.GradeRunID != "" {
		links["grade"] = "/api/v2/grade-runs/" + v.GradeRunID
	}
	return links
}
func (s *Service) badCaseEvidence(ctx context.Context, st *store.Store, r domain.BadCaseRevision, ref domain.EvidenceRef, remaining *int64) (BadCaseEvidence, error) {
	v := BadCaseEvidence{Kind: ref.Kind, ID: ref.ID, SHA256: ref.SHA256, Availability: "unavailable", Reason: "evidence_unavailable"}
	if ref.Kind == "error" {
		v.ID = domain.SHA256([]byte(ref.ID))
	}
	if !badCaseEvidenceValid(ref) {
		return BadCaseEvidence{Kind: "unknown", Availability: "unavailable", Reason: "invalid_reference"}, nil
	}
	bound, err := st.BadCaseEvidenceBound(ctx, r.AttemptID, stringID(r.ScoreID), ref)
	if err != nil {
		return v, err
	}
	if !bound {
		return v, nil
	}
	switch ref.Kind {
	case "artifact":
		v.URL = "/api/v2/artifacts/" + ref.ID
		a, deployment, err := st.BadCaseArtifact(ctx, ref.ID, r.AttemptID)
		if err != nil {
			return v, err
		}
		if a.State != "published" {
			v.Reason = "artifact_" + a.State
			return v, nil
		}
		if a.Size > *remaining {
			v.Reason = "verification_limit"
			return v, nil
		}
		*remaining -= a.Size
		root, err := traceingest.OwnerRoot(s.DataRoot, deployment, a.Owner)
		if err != nil {
			return v, nil
		}
		f, err := artifacts.OpenPublishedFile(root, a)
		if err != nil {
			return v, nil
		}
		_ = f.Close()
	case "event":
		available, err := st.BadCaseEventAvailable(ctx, r.AttemptID, ref.ID, ref.SHA256)
		if err != nil {
			return v, err
		}
		if !available {
			return v, nil
		}
		seq, _ := strconv.ParseInt(ref.ID, 10, 64)
		v.URL = fmt.Sprintf("/api/v2/attempts/%s/events?after=%d&limit=1", r.AttemptID, seq-1)
	case "input_manifest":
		// Private manifests are identified by hash, not copied or linked to files.
	case "error":
		v.Reason = "score_reference_only"
		return v, nil
	default:
		return v, nil
	}
	v.Availability = "available"
	v.Reason = ""
	return v, nil
}
func (s *Service) ExportBadCase(ctx context.Context, id, revision string) (BadCaseExport, error) {
	v, err := s.BadCase(ctx, id, revision)
	if err != nil {
		return BadCaseExport{}, err
	}
	return BadCaseExport{SchemaVersion: domain.BadCaseSchema, RedactionVersion: domain.BadCaseRedaction, ExportedAt: v.EvidenceCheckedAt, BadCaseID: v.ID, Revision: v.Revision, Source: v.Source, Evidence: v.Evidence, Links: v.Links}, nil
}

func (s *Service) BadCases(ctx context.Context, in BadCaseQuery) (BadCasePage, error) {
	out := BadCasePage{Items: []BadCaseListItem{}}
	if in.Status != "" && !domain.BadCaseStatus(in.Status) || in.Category != "" && !domain.BadCaseCategory(in.Category) || in.ExperimentID != "" && !domain.ValidID(in.ExperimentID) || in.SampleID != "" && !domain.ValidID(in.SampleID) || !domain.OneOf(in.SourceKind, "", "fake", "real") {
		return out, problem(422, "invalid_input", "invalid case filter")
	}
	f := store.BadCaseFilter{Status: in.Status, Category: in.Category, ExperimentID: in.ExperimentID, SampleID: in.SampleID, SourceKind: in.SourceKind}
	raw, _ := domain.CanonicalJSON(f)
	scope := "bad_cases:" + domain.SHA256(raw)
	limit, before, id, err := pageBoundary(PageInput{Limit: in.Limit, Cursor: in.Cursor}, scope)
	if err != nil {
		return out, err
	}
	tx, err := store.BeginRead(ctx, s.Pool)
	if err != nil {
		return out, translate(err)
	}
	defer tx.Rollback(context.Background())
	st := store.New(tx)
	rows, err := st.BadCasePage(ctx, f, limit+1, before, id)
	if err != nil {
		return out, translate(err)
	}
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		out.NextCursor = pageCursor(last.UpdatedAt, last.ID, scope)
	}
	for _, row := range rows {
		c, err := st.BadCase(ctx, row.ID, false)
		if err != nil {
			return out, translate(err)
		}
		r, err := st.BadCaseRevision(ctx, c.ID, stringID(c.CurrentRevisionID))
		if err != nil {
			return out, translate(err)
		}
		source, private, err := s.badCaseSource(ctx, st, r, false)
		if err != nil {
			return out, translate(err)
		}
		a := badCaseAnnotation(r, private...)
		out.Items = append(out.Items, BadCaseListItem{ID: c.ID, RevisionID: r.ID, ExperimentID: source.ExperimentID, SampleID: c.SampleID, AttemptID: r.AttemptID, SourceKind: source.SourceKind, Status: c.Status, Category: a.Category, Notes: a.Notes, UpdatedAt: c.UpdatedAt})
	}
	return out, nil
}
func (s *Service) BadCaseRevisions(ctx context.Context, id string, in PageInput) (BadCaseRevisionPage, error) {
	out := BadCaseRevisionPage{Items: []BadCaseRevisionView{}}
	if !domain.ValidID(id) {
		return out, problem(422, "invalid_input", "invalid case identifier")
	}
	scope := "bad_case_revisions:" + id
	limit, before, lastID, err := pageBoundary(in, scope)
	if err != nil {
		return out, err
	}
	tx, err := store.BeginRead(ctx, s.Pool)
	if err != nil {
		return out, translate(err)
	}
	defer tx.Rollback(context.Background())
	st := store.New(tx)
	_, err = st.BadCase(ctx, id, false)
	if err != nil {
		return out, translate(err)
	}
	rows, err := st.BadCaseRevisions(ctx, id, limit+1, before, lastID)
	if err != nil {
		return out, translate(err)
	}
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		out.NextCursor = pageCursor(last.CreatedAt, last.ID, scope)
	}
	for _, r := range rows {
		_, private, err := s.badCaseSource(ctx, st, r, false)
		if err != nil {
			return out, translate(err)
		}
		a := badCaseAnnotation(r, private...)
		out.Items = append(out.Items, BadCaseRevisionView{ID: r.ID, ParentID: r.ParentID, CreatedAt: r.CreatedAt, Annotation: a, Legacy: a.SchemaVersion != domain.BadCaseSchema})
	}
	return out, nil
}
