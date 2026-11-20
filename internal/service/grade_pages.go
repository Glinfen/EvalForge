package service

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"agentcontrolplane/internal/artifacts"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/evaluation"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func nodeMap(ctx context.Context, st *store.Store, revision string, dst io.Writer) (*runner.GradeNodeMap, error) {
	h := sha256.New()
	out := bufio.NewWriter(io.MultiWriter(dst, h))
	m := runner.GradeNodeMap{Schema: runner.MetricPagesSchema}
	cursor := int64(-1)
	for {
		nodes, err := st.TraceNodes(ctx, revision, cursor, 128, "", 0, false)
		if err != nil {
			return nil, err
		}
		for _, n := range nodes {
			if n.NodeOrder <= cursor {
				return nil, evidenceInsufficient()
			}
			raw, err := domain.CanonicalJSON(n)
			if err != nil {
				return nil, err
			}
			if _, err = out.Write(append(raw, '\n')); err != nil {
				return nil, err
			}
			m.Count++
			cursor = n.NodeOrder
		}
		if len(nodes) < 128 {
			break
		}
	}
	if err := out.Flush(); err != nil {
		return nil, err
	}
	m.SHA256 = hex.EncodeToString(h.Sum(nil))
	return &m, nil
}

// The API only hashes the immutable index. Only the worker writes the shared input.
func (s *Service) materializeGradeNodes(ctx context.Context, e runner.ExecutionV2) error {
	base, err := os.OpenRoot(s.DataRoot)
	if err != nil {
		return err
	}
	defer base.Close()
	dir := filepath.Join(s.deployment(), "grade", e.Run.Owner.ID, "input")
	if err = base.MkdirAll(dir, 0755); err != nil {
		return err
	}
	tmp := filepath.Join(dir, ".nodes-"+uuid.NewString())
	f, err := base.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	defer func() { f.Close(); base.Remove(tmp) }()
	d, err := nodeMap(ctx, store.New(s.Pool), e.Run.Grading.Trace.ID, f)
	if err != nil {
		return err
	}
	if *d != *e.Run.Grading.NodeMap {
		return evidenceInsufficient()
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return base.Rename(tmp, filepath.Join(dir, "grade-nodes.jsonl"))
}

type scorePage struct {
	Name   string `json:"name"`
	Count  int    `json:"count"`
	SHA256 string `json:"sha256"`
}
type scoreIndex struct {
	Schema      string      `json:"schema"`
	GradeID     string      `json:"grade_id"`
	TraceID     string      `json:"trace_revision_id"`
	InputSHA256 string      `json:"input_sha256"`
	Count       int         `json:"count"`
	Pages       []scorePage `json:"pages"`
}

func readScoreFile(f *zip.File, limit int) ([]byte, error) {
	if f.Method != zip.Store || f.UncompressedSize64 > uint64(limit) {
		return nil, evidenceInsufficient()
	}
	rc, err := f.Open()
	if err != nil {
		return nil, evidenceInsufficient()
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, int64(limit)+1))
	if err != nil || len(data) > limit {
		return nil, evidenceInsufficient()
	}
	return data, nil
}

func (s *Service) stageGradePages(ctx context.Context, run runner.RunV2, root string, artifact domain.ArtifactV2) error {
	f, err := artifacts.OpenPublishedFile(root, artifact)
	if err != nil {
		return err
	}
	defer f.Close()
	raw, err := domain.CanonicalJSON(run)
	if err != nil {
		return err
	}
	inputHash := domain.SHA256(raw)
	idx, err := scanScorePages(f, artifact.Size, run, func(i int, p scorePage, b []byte) error { return s.stageScorePage(ctx, run, inputHash, i, p, b) })
	if err != nil {
		return err
	}
	var targets, saved, pages int
	err = s.Pool.QueryRow(ctx, `SELECT (SELECT count(DISTINCT (target_ref->>'trajectory_id',target_ref->>'call_id')) FROM trace_nodes WHERE trace_revision_id=$2 AND target_kind='tool_call'),
    (SELECT count(*) FROM grade_score_staging WHERE grade_id=$1),(SELECT count(*) FROM grade_score_pages WHERE grade_id=$1)`, run.Owner.ID, idx.TraceID).Scan(&targets, &saved, &pages)
	if err != nil {
		return err
	}
	if idx.Count != saved || saved != len(evaluation.RuleMetrics)-2+2*targets || len(idx.Pages) != pages {
		return problem(422, "score_pages_invalid", "评分分片缺少完整的指标或工具调用")
	}
	return nil
}

func scanScorePages(f io.ReaderAt, size int64, run runner.RunV2, stage func(int, scorePage, []byte) error) (scoreIndex, error) {
	var idx scoreIndex
	z, err := zip.NewReader(f, size)
	if err != nil || len(z.File) < 2 || z.File[len(z.File)-1].Name != "manifest.json" {
		return idx, problem(422, "score_pages_invalid", "评分归档不完整或缺少清单")
	}
	data, err := readScoreFile(z.File[len(z.File)-1], domain.MaxProtocolBytes)
	if err != nil {
		return idx, err
	}
	if domain.DecodeStrict(data, &idx) != nil || idx.Schema != runner.MetricPagesSchema || idx.GradeID != run.Owner.ID || idx.TraceID != run.Grading.Trace.ID || idx.InputSHA256 != run.InputSHA256 || len(idx.Pages) != len(z.File)-1 {
		return idx, problem(422, "score_pages_invalid", "评分清单的执行、轨迹版本或分片数量不符")
	}
	count := 0
	for i, p := range idx.Pages {
		if p.Name != fmt.Sprintf("scores-%06d.jsonl", i) || p.Name != z.File[i].Name || p.Count <= 0 {
			return idx, problem(422, "score_pages_invalid", fmt.Sprintf("评分分片 %d 缺失或顺序不符", i))
		}
		b, err := readScoreFile(z.File[i], 256*1024)
		if err != nil || domain.SHA256(b) != p.SHA256 {
			return idx, problem(422, "score_pages_invalid", fmt.Sprintf("评分分片 %d 校验失败", i))
		}
		if err = stage(i, p, b); err != nil {
			return idx, err
		}
		count += p.Count
	}
	if count != idx.Count {
		return idx, problem(422, "score_pages_invalid", "评分清单的总条数不符")
	}
	return idx, nil
}

func (s *Service) stageScorePage(ctx context.Context, run runner.RunV2, inputHash string, i int, p scorePage, data []byte) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var digest string
	err = tx.QueryRow(ctx, `INSERT INTO grade_score_pages(grade_id,page_index,page_sha256,score_count) VALUES($1,$2,$3,$4) ON CONFLICT DO NOTHING RETURNING page_sha256`, run.Owner.ID, i, p.SHA256, p.Count).Scan(&digest)
	if errors.Is(err, pgx.ErrNoRows) {
		err = tx.QueryRow(ctx, `SELECT page_sha256 FROM grade_score_pages WHERE grade_id=$1 AND page_index=$2 AND score_count=$3`, run.Owner.ID, i, p.Count).Scan(&digest)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && digest != p.SHA256 {
			return evidenceInsufficient()
		}
		return err
	}
	if err != nil {
		return err
	}
	if !bytes.HasSuffix(data, []byte{'\n'}) {
		return evidenceInsufficient()
	}
	lines := bytes.Split(data[:len(data)-1], []byte{'\n'})
	if len(lines) != p.Count {
		return evidenceInsufficient()
	}
	for _, line := range lines {
		var v domain.Score
		if domain.DecodeStrict(line, &v) != nil || v.Validate() != nil || v.GradeRunID != run.Owner.ID || v.Source != "rule" || v.MetricVersion != "1" || !slices.Contains(evaluation.RuleMetrics, v.MetricKey) || v.ProducerRevision != run.Grading.Evaluator.Name+"@"+run.Grading.Evaluator.Revision {
			return evidenceInsufficient()
		}
		node := v.MetricKey == "tool.execution_success" || v.MetricKey == "tool.argument_schema_valid"
		if node && (v.TargetKind != "tool_call" || v.TargetRef == nil || v.TargetRef.TraceRevisionID != run.Grading.Trace.ID) || !node && (v.TargetKind != "attempt" || v.TargetKey != run.AttemptID || v.TargetRef != nil) {
			return evidenceInsufficient()
		}
		if v.ID != uuid.NewSHA1(uuid.MustParse(run.Owner.ID), []byte(v.MetricKey+"/"+v.TargetKey)).String() {
			return evidenceInsufficient()
		}
		for _, ev := range v.Evidence {
			ok := ev.Kind == "input_manifest" && ev.ID == run.Owner.ID && ev.SHA256 == inputHash
			for _, a := range run.Grading.Artifacts {
				ok = ok || ev.Kind == "artifact" && ev.ID == a.ID && ev.SHA256 == a.SHA256
			}
			if !ok {
				return evidenceInsufficient()
			}
		}
	}
	records := append(append([]byte{'['}, bytes.Join(lines, []byte{','})...), ']')
	tag, err := tx.Exec(ctx, `INSERT INTO grade_score_staging(grade_id,page_index,score)
	SELECT $1,$2,s FROM jsonb_array_elements($3::jsonb) s WHERE s->>'target_kind'='attempt' OR EXISTS
	(SELECT 1 FROM trace_nodes n WHERE n.trace_revision_id=$4 AND n.node_key=s->>'target_key' AND n.target_kind=s->>'target_kind' AND n.target_ref=s->'target_ref')`, run.Owner.ID, i, records, run.Grading.Trace.ID)
	if err != nil {
		var pg *pgconn.PgError
		if errors.As(err, &pg) && pg.Code == "23505" {
			return evidenceInsufficient()
		}
		return err
	}
	if int(tag.RowsAffected()) != p.Count {
		return evidenceInsufficient()
	}
	return tx.Commit(ctx)
}

func publishGradePages(ctx context.Context, tx pgx.Tx, id string) (int, error) {
	tag, err := tx.Exec(ctx, `INSERT INTO scores(id,grade_run_id,metric_key,metric_version,target_kind,target_key,target_ref,status,reason_code,value_type,value,unit,source,producer_revision,evidence,explanation,created_at)
	SELECT score_id,grade_id,metric_key,score->>'metric_version',score->>'target_kind',target_key,NULLIF(score->'target_ref','null'::jsonb),score->>'status',score->>'reason_code',score->>'value_type',score->'value',score->>'unit',score->>'source',score->>'producer_revision',score->'evidence',score->>'explanation',now() FROM grade_score_staging WHERE grade_id=$1`, id)
	return int(tag.RowsAffected()), err
}
