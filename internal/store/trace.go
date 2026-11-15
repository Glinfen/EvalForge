package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/observability"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var ErrTraceConflict = errors.New("trace source identity, content or offset conflict")
var ErrTraceBatch = errors.New("invalid trace batch")
var ErrTraceOffsetAdvanced = errors.New("trace offset advanced; reread the committed prefix")
var ErrTracePayloadUnavailable = errors.New("original trace event payload is unavailable")

// InvalidTraceEventError identifies the bad event in a rolled-back batch, so
// the file reader can commit only its validated prefix before stopping the source.
type InvalidTraceEventError struct{ Index int }

func (e *InvalidTraceEventError) Error() string {
	return fmt.Sprintf("invalid trace event at batch index %d", e.Index)
}
func (e *InvalidTraceEventError) Unwrap() error { return ErrTraceBatch }

func traceDataError(err error) bool {
	var dataError *pgconn.PgError
	return errors.As(err, &dataError) && domain.OneOf(dataError.Code, "23514", "22003", "22021", "22P02", "22P05")
}

// AppendTraceBatch is the only event write entry point, shared by production
// ingestion and synthetic producers. It owns the short transaction so metrics
// cannot count rows which a caller subsequently rolls back.
func AppendTraceBatch(ctx context.Context, pool *pgxpool.Pool, b domain.TraceBatch) (out domain.TraceAppend, err error) {
	start := time.Now()
	defer func() {
		observability.Default.TraceCommit.Observe(time.Since(start).Seconds())
		if errors.Is(err, ErrTraceConflict) {
			observability.Default.TraceEvents.WithLabelValues("conflict").Inc()
		}
	}()
	if !domain.ValidID(b.AttemptID) || !validSource(b.SourceID) || b.Identity == "" || len(b.Identity) > 256 || b.StartOffset < 0 || b.EndOffset < b.StartOffset || b.EndOffset > domain.MaxRawTraceBytes || !domain.SHA256Pattern.MatchString(b.PrefixSHA256) || len(b.Events) > domain.MaxTraceBatchEvents {
		return out, ErrTraceBatch
	}
	size := 0
	canonical := make([]string, len(b.Events))
	for n, e := range b.Events {
		raw, validationErr := validatedTracePayload(e)
		if e.AttemptID != b.AttemptID || e.SourceID != b.SourceID || validationErr != nil {
			return out, &InvalidTraceEventError{Index: n}
		}
		canonical[n] = string(raw)
		encoded, _ := json.Marshal(e)
		size += len(encoded)
	}
	if size > domain.MaxTraceBatchBytes {
		return out, ErrTraceBatch
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback(context.Background())
	if _, err = tx.Exec(ctx, `INSERT INTO trace_streams(attempt_id) SELECT id FROM attempts WHERE id=$1 AND protocol_major=2 ON CONFLICT DO NOTHING`, b.AttemptID); err != nil {
		return out, err
	}
	var next int64
	if err = tx.QueryRow(ctx, `SELECT next_ingest_seq FROM trace_streams WHERE attempt_id=$1 FOR UPDATE`, b.AttemptID).Scan(&next); err != nil {
		return out, err
	}
	var identity, problem string
	var offset int64
	err = tx.QueryRow(ctx, `SELECT file_identity,byte_offset,problem FROM trace_offsets WHERE attempt_id=$1 AND source_id=$2`, b.AttemptID, b.SourceID).Scan(&identity, &offset, &problem)
	fresh := errors.Is(err, pgx.ErrNoRows)
	if err != nil && !fresh {
		return out, err
	}
	missing := !fresh && problem == "missing" && offset == 0
	if !fresh && (identity != b.Identity && !missing || problem == "replaced" || problem == "integrity_conflict" || b.StartOffset > offset) || fresh && b.StartOffset != 0 {
		return out, ErrTraceConflict
	}
	// Another reader may have committed part of this append-only prefix. Do not
	// confuse a stale read position with changed evidence or count it as conflict.
	if !fresh && b.StartOffset < offset && b.EndOffset > offset {
		return out, ErrTraceOffsetAdvanced
	}
	out, err = writeTraceEvents(ctx, tx, b, canonical, next, fresh || b.EndOffset > offset)
	if err != nil {
		return out, err
	}
	next += int64(out.Inserted)
	if fresh || missing || b.EndOffset > offset {
		_, err = tx.Exec(ctx, `INSERT INTO trace_offsets(attempt_id,source_id,file_identity,byte_offset,prefix_sha256) VALUES($1,$2,$3,$4,$5) ON CONFLICT(attempt_id,source_id) DO UPDATE SET byte_offset=EXCLUDED.byte_offset,prefix_sha256=EXCLUDED.prefix_sha256,file_identity=EXCLUDED.file_identity`, b.AttemptID, b.SourceID, b.Identity, b.EndOffset, b.PrefixSHA256)
		if err != nil {
			return out, err
		}
	}
	if _, err = tx.Exec(ctx, `UPDATE trace_streams SET next_ingest_seq=$2 WHERE attempt_id=$1`, b.AttemptID, next); err != nil {
		return out, err
	}
	if err = tx.Commit(ctx); err != nil {
		return domain.TraceAppend{}, err
	}
	out.NextCursor = next - 1
	observability.Default.TraceEvents.WithLabelValues("inserted").Add(float64(out.Inserted))
	observability.Default.TraceEvents.WithLabelValues("duplicate").Add(float64(out.Duplicates))
	return out, nil
}

func writeTraceEvents(ctx context.Context, tx pgx.Tx, b domain.TraceBatch, canonical []string, next int64, allowNew bool) (out domain.TraceAppend, err error) {
	if allowNew && len(b.Events) > 1 {
		// The stream lock reserves the cursor range. A replay or invalid event
		// rolls back the COPY before the ordered path checks individual rows.
		sp, err := tx.Begin(ctx)
		if err != nil {
			return out, err
		}
		_, err = sp.CopyFrom(ctx, pgx.Identifier{"trace_events"},
			[]string{"attempt_id", "source_id", "source_seq", "ingest_seq", "sha256", "canonical_payload"},
			pgx.CopyFromSlice(len(b.Events), func(i int) ([]any, error) {
				e := b.Events[i]
				return []any{b.AttemptID, b.SourceID, e.SourceSeq, next + int64(i), e.SHA256, canonical[i]}, nil
			}))
		if err == nil {
			if err = sp.Commit(ctx); err != nil {
				return out, err
			}
			out.Inserted = len(b.Events)
			return out, nil
		}
		var pgErr *pgconn.PgError
		if !traceDataError(err) && !(errors.As(err, &pgErr) && pgErr.Code == "23505") {
			return out, err
		}
		if err = sp.Rollback(ctx); err != nil {
			return out, err
		}
	}
	for n, e := range b.Events {
		var hash string
		var missingOriginal bool
		err = tx.QueryRow(ctx, `SELECT sha256,original IS NULL FROM trace_event_evidence WHERE attempt_id=$1 AND source_id=$2 AND source_seq=$3`, b.AttemptID, b.SourceID, e.SourceSeq).Scan(&hash, &missingOriginal)
		if err == nil {
			if hash != e.SHA256 {
				return out, ErrTraceConflict
			}
			if missingOriginal {
				// Restore only authenticated source bytes for a pre-schema-10 row.
				if _, err = tx.Exec(ctx, `INSERT INTO trace_event_payloads(attempt_id,source_id,source_seq,canonical_payload) VALUES($1,$2,$3,$4) ON CONFLICT DO NOTHING`, b.AttemptID, b.SourceID, e.SourceSeq, canonical[n]); err != nil {
					if traceDataError(err) {
						return out, &InvalidTraceEventError{Index: n}
					}
					return out, err
				}
			}
			out.Duplicates++
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return out, err
		} else {
			if !allowNew {
				return out, ErrTraceConflict
			}
			if _, err = tx.Exec(ctx, `INSERT INTO trace_events(attempt_id,source_id,source_seq,ingest_seq,sha256,canonical_payload) VALUES($1,$2,$3,$4,$5,$6)`, b.AttemptID, b.SourceID, e.SourceSeq, next, e.SHA256, canonical[n]); err != nil {
				if traceDataError(err) {
					return out, &InvalidTraceEventError{Index: n}
				}
				return out, err
			}
			next++
			out.Inserted++
		}
	}
	return out, nil
}

// ValidateTraceEvent lets the file reader commit a valid prefix before an event
// which cannot be stored. AppendTraceBatch repeats the check for every producer.
func ValidateTraceEvent(e domain.TraceEvent) error {
	_, err := validatedTracePayload(e)
	return err
}

func validatedTracePayload(e domain.TraceEvent) ([]byte, error) {
	raw, err := domain.CanonicalJSON(e.Payload)
	var obj map[string]json.RawMessage
	if err != nil || json.Unmarshal(raw, &obj) != nil || obj == nil || e.SourceSeq < 0 || jsonbSize(raw) > domain.MaxTraceInlineBytes || domain.SHA256(raw) != e.SHA256 {
		return nil, ErrTraceBatch
	}
	if hasJSONNUL(raw) {
		return nil, ErrTraceBatch
	}
	return raw, nil
}

func hasJSONNUL(raw []byte) bool {
	// PostgreSQL JSONB cannot represent NUL, including in object keys. Skip
	// escaped backslashes so the literal text "\\u0000" remains valid evidence.
	for n := 0; n < len(raw); n++ {
		if raw[n] == '\\' {
			n++
			if n+4 < len(raw) && string(raw[n:n+5]) == "u0000" {
				return true
			}
		}
	}
	return false
}

// jsonb::text adds spaces after structural separators. Count those bytes before
// the SQL constraint, so dense arrays don't turn a permanent quota error into a
// repeated database retry. Numeric expansion is also guarded by PostgreSQL.
func jsonbSize(raw []byte) int {
	size := len(raw)
	quoted, escaped := false, false
	for _, c := range raw {
		if quoted {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				quoted = false
			}
		} else if c == '"' {
			quoted = true
		} else if c == ',' || c == ':' {
			size++
		}
	}
	return size
}
func validSource(s string) bool {
	return s != "" && len(s) <= 180 && !strings.ContainsAny(s, "\x00\r\n")
}

// Missing canonical evidence can be restored only by a matching source replay,
// never by guessing the spelling which JSONB already discarded.
func (s *Store) TracePayloadsMissing(ctx context.Context, id, source string) (bool, error) {
	var missing bool
	err := s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM trace_events e WHERE attempt_id=$1 AND source_id=$2 AND canonical_payload IS NULL AND NOT EXISTS(SELECT 1 FROM trace_event_payloads p WHERE (p.attempt_id,p.source_id,p.source_seq)=(e.attempt_id,e.source_id,e.source_seq)))`, id, source).Scan(&missing)
	return missing, err
}
func (s *Store) TraceOffsets(ctx context.Context, id string) ([]domain.TraceOffset, error) {
	rows, err := s.db.Query(ctx, `SELECT source_id,file_identity,byte_offset,prefix_sha256,problem FROM trace_offsets WHERE attempt_id=$1 ORDER BY source_id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.TraceOffset{}
	for rows.Next() {
		var o domain.TraceOffset
		if err = rows.Scan(&o.SourceID, &o.Identity, &o.ByteOffset, &o.SHA256, &o.Problem); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}
func (s *Store) TraceProblem(ctx context.Context, id, source, identity, problem string) error {
	_, err := s.db.Exec(ctx, `INSERT INTO trace_streams(attempt_id) VALUES($1) ON CONFLICT DO NOTHING`, id)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `INSERT INTO trace_offsets(attempt_id,source_id,file_identity,byte_offset,problem) VALUES($1,$2,$3,0,$4) ON CONFLICT(attempt_id,source_id) DO UPDATE SET problem=CASE WHEN trace_offsets.problem IN ('replaced','integrity_conflict') THEN trace_offsets.problem ELSE EXCLUDED.problem END`, id, source, identity, problem)
	return err
}

// TraceEventPageSQL is also used to capture the production cursor plan in tracebench.
const TraceEventPageSQL = `SELECT attempt_id,source_id,source_seq,ingest_seq,sha256,COALESCE(original,legacy_payload::text),original IS NOT NULL
 FROM trace_event_evidence WHERE attempt_id=$1 AND ingest_seq>$2 ORDER BY ingest_seq LIMIT $3`

func (s *Store) TraceEvents(ctx context.Context, id string, after int64, limit int) (out domain.TracePage, err error) {
	start := time.Now()
	defer func() { observability.Default.TraceQuery.Observe(time.Since(start).Seconds()) }()
	out = domain.TracePage{Items: []domain.TraceEvent{}, NextCursor: after, Completeness: "unavailable", MissingRanges: []domain.TraceGap{}}
	if after < 0 || limit < 1 || limit > 500 {
		return out, ErrTraceBatch
	}
	var found bool
	if err = s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM attempts WHERE id=$1 AND protocol_major=2)`, id).Scan(&found); err != nil {
		return out, err
	}
	if !found {
		return out, pgx.ErrNoRows
	}
	rows, err := s.db.Query(ctx, TraceEventPageSQL, id, after, limit+1)
	if err != nil {
		return out, err
	}
	bytes := 0
	for rows.Next() {
		var e domain.TraceEvent
		var hasOriginal bool
		if err = rows.Scan(&e.AttemptID, &e.SourceID, &e.SourceSeq, &e.IngestSeq, &e.SHA256, &e.Payload, &hasOriginal); err != nil {
			rows.Close()
			return out, err
		}
		n := len(e.Payload) + 512
		if len(out.Items) == limit || bytes+n > 1024*1024 {
			out.HasMore = true
			break
		}
		// New rows already contain the exact immutable bytes hashed at ingest.
		// Legacy JSONB projections still need normalization before verification.
		if !hasOriginal {
			e.Payload, err = domain.CanonicalJSON(e.Payload)
		}
		if err != nil || domain.SHA256(e.Payload) != e.SHA256 {
			rows.Close()
			return out, ErrTracePayloadUnavailable
		}
		bytes += n
		out.Items = append(out.Items, e)
		out.NextCursor = e.IngestSeq
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return out, err
	}
	if out.Sources, err = s.TraceOffsets(ctx, id); err != nil {
		return out, err
	}
	err = s.db.QueryRow(ctx, `SELECT completeness FROM trace_collections WHERE attempt_id=$1`, id).Scan(&out.Completeness)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return out, err
	}
	rows, err = s.db.Query(ctx, `SELECT source_id,previous+1,source_seq-1 FROM (SELECT source_id,source_seq,lag(source_seq,1,-1::bigint) OVER(PARTITION BY source_id ORDER BY source_seq) previous FROM trace_events WHERE attempt_id=$1) e WHERE source_seq>previous+1 ORDER BY source_id,source_seq LIMIT 500`, id)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var g domain.TraceGap
		if err = rows.Scan(&g.SourceID, &g.First, &g.Last); err != nil {
			return out, err
		}
		out.MissingRanges = append(out.MissingRanges, g)
	}
	if err = rows.Err(); err != nil {
		return out, err
	}
	rows.Close()
	rows, err = s.db.Query(ctx, `WITH latest AS (SELECT source_manifest FROM trace_revisions WHERE attempt_id=$1 ORDER BY created_at DESC,id DESC LIMIT 1), expected AS (SELECT value->>'source_id' source_id,(value->>'final_seq')::bigint final_seq FROM latest,jsonb_array_elements(COALESCE(source_manifest->'sources','[]')) x(value)) SELECT x.source_id,COALESCE(max(e.source_seq),-1)+1,x.final_seq FROM expected x LEFT JOIN trace_events e ON e.attempt_id=$1 AND e.source_id=x.source_id GROUP BY x.source_id,x.final_seq HAVING COALESCE(max(e.source_seq),-1)<x.final_seq ORDER BY x.source_id LIMIT $2`, id, 500-len(out.MissingRanges))
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var g domain.TraceGap
		if err = rows.Scan(&g.SourceID, &g.First, &g.Last); err != nil {
			return out, err
		}
		out.MissingRanges = append(out.MissingRanges, g)
	}
	return out, rows.Err()
}

// SealTrace checks the collection barrier under the same stream lock used by
// writers. A valid ATIF file alone never establishes source completeness.
func SealTrace(ctx context.Context, pool *pgxpool.Pool, r domain.TraceRevision, sources []domain.TraceSource, native []domain.ArtifactV2, nodes []domain.TraceNode, declared string) (domain.TraceRevision, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return r, err
	}
	defer tx.Rollback(context.Background())
	if _, err = tx.Exec(ctx, `INSERT INTO trace_streams(attempt_id) VALUES($1) ON CONFLICT DO NOTHING`, r.AttemptID); err != nil {
		return r, err
	}
	var next int64
	if err = tx.QueryRow(ctx, `SELECT next_ingest_seq FROM trace_streams WHERE attempt_id=$1 FOR UPDATE`, r.AttemptID).Scan(&next); err != nil {
		return r, err
	}
	r.Coverage = "complete"
	if len(sources) == 0 || declared == "unavailable" {
		r.Coverage = "unavailable"
	} else if declared != "complete" {
		r.Coverage = "gapped"
	}
	seen := map[string]bool{}
	for _, src := range sources {
		if !validSource(src.SourceID) || seen[src.SourceID] || src.FinalSeq < -1 || src.ByteLength < 0 || src.ByteLength > domain.MaxRawTraceBytes || !domain.SHA256Pattern.MatchString(src.SHA256) {
			return r, ErrTraceBatch
		}
		seen[src.SourceID] = true
		var offset, count, max int64
		var hash, identity, problem string
		err = tx.QueryRow(ctx, `SELECT byte_offset,prefix_sha256,file_identity,problem FROM trace_offsets WHERE attempt_id=$1 AND source_id=$2`, r.AttemptID, src.SourceID).Scan(&offset, &hash, &identity, &problem)
		if errors.Is(err, pgx.ErrNoRows) {
			r.Coverage = "gapped"
			continue
		}
		if err != nil {
			return r, err
		}
		if err = tx.QueryRow(ctx, `SELECT count(*),COALESCE(max(source_seq),-1) FROM trace_events WHERE attempt_id=$1 AND source_id=$2`, r.AttemptID, src.SourceID).Scan(&count, &max); err != nil {
			return r, err
		}
		if offset != src.ByteLength || hash != src.SHA256 || identity != src.Identity || problem != "" || src.Truncated || max != src.FinalSeq || count != src.FinalSeq+1 {
			r.Coverage = "gapped"
		}
	}
	var tracked int
	if err = tx.QueryRow(ctx, `SELECT count(*) FROM trace_offsets WHERE attempt_id=$1`, r.AttemptID).Scan(&tracked); err != nil {
		return r, err
	}
	if tracked != len(sources) {
		r.Coverage = "gapped"
	}
	for _, a := range native {
		var exists bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM artifacts a JOIN execution_sessions s ON (a.owner_kind,a.owner_id)=(s.owner_kind,s.owner_id) WHERE a.id=$1 AND a.sha256=$2 AND a.state='published' AND s.attempt_id=$3)`, a.ID, a.SHA256, r.AttemptID).Scan(&exists); err != nil {
			return r, err
		}
		if !exists {
			return r, ErrTraceConflict
		}
	}
	manifest, _ := domain.NativeTraceManifest(sources, native)
	if domain.SHA256(manifest) != r.NativeManifestSHA256 {
		return r, ErrTraceBatch
	}
	// ID includes final coverage, so later completion adds a revision.
	r.ID = domainTraceID(r)
	tag, err := tx.Exec(ctx, `INSERT INTO trace_revisions(id,attempt_id,native_manifest_sha256,converter_revision,atif_schema,artifact_id,artifact_sha256,coverage,source_manifest,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,clock_timestamp()) ON CONFLICT(id) DO NOTHING`, r.ID, r.AttemptID, r.NativeManifestSHA256, r.ConverterRevision, r.ATIFSchema, r.ArtifactID, r.ArtifactSHA256, r.Coverage, manifest)
	if err != nil {
		if traceDataError(err) {
			return r, ErrTraceBatch
		}
		return r, err
	}
	if tag.RowsAffected() > 0 {
		for _, n := range nodes {
			var ref map[string]any
			if json.Unmarshal(n.TargetRef, &ref) != nil || ref == nil {
				return r, ErrTraceBatch
			}
			ref["trace_revision_id"] = r.ID
			raw, canonicalErr := domain.CanonicalJSON(ref)
			if canonicalErr != nil || hasJSONNUL(raw) {
				return r, ErrTraceBatch
			}
			if _, err = tx.Exec(ctx, `INSERT INTO trace_nodes(trace_revision_id,node_key,node_order,target_kind,target_ref,step_id,is_error) VALUES($1,$2,$3,$4,$5,$6,$7)`, r.ID, n.NodeKey, n.NodeOrder, n.TargetKind, raw, n.StepID, n.Error); err != nil {
				if traceDataError(err) {
					return r, ErrTraceBatch
				}
				return r, err
			}
		}
	}
	state := "partial"
	if r.Coverage == "complete" {
		state = "complete"
	}
	// The stream lock also serializes promotion of the current revision. A retry
	// may restore that revision's view after a temporary collection error, while
	// replaying an older immutable revision cannot replace a newer view.
	if _, err = tx.Exec(ctx, `INSERT INTO trace_collections(attempt_id,state,completeness,reason,trace_revision_id) VALUES($1,$2,$3,'',$4) ON CONFLICT(attempt_id) DO UPDATE SET state=EXCLUDED.state,completeness=EXCLUDED.completeness,reason='',trace_revision_id=EXCLUDED.trace_revision_id,updated_at=now() WHERE $5 OR trace_collections.trace_revision_id=EXCLUDED.trace_revision_id`, r.AttemptID, state, r.Coverage, r.ID, tag.RowsAffected() > 0); err != nil {
		return r, err
	}
	return r, tx.Commit(ctx)
}
func (s *Store) CollectionStatus(ctx context.Context, id, state, coverage, reason string) error {
	_, err := s.db.Exec(ctx, `INSERT INTO trace_collections(attempt_id,state,completeness,reason) VALUES($1,$2,$3,$4) ON CONFLICT(attempt_id) DO UPDATE SET state=EXCLUDED.state,completeness=EXCLUDED.completeness,reason=EXCLUDED.reason,updated_at=now()`, id, state, coverage, reason)
	return err
}
func (s *Store) CollectionView(ctx context.Context, id string) (state, coverage string, err error) {
	err = s.db.QueryRow(ctx, `SELECT state,completeness FROM trace_collections WHERE attempt_id=$1`, id).Scan(&state, &coverage)
	return
}
func (s *Store) TraceRevisions(ctx context.Context, id, include string) ([]domain.ListedTraceRevision, error) {
	rows, err := s.db.Query(ctx, `
		SELECT id,attempt_id,native_manifest_sha256,converter_revision,atif_schema,artifact_id,artifact_sha256,coverage,is_current
		FROM (
			SELECT r.*, r.id IS NOT DISTINCT FROM c.trace_revision_id AS is_current
			FROM trace_revisions r LEFT JOIN trace_collections c ON c.attempt_id=r.attempt_id
			WHERE r.attempt_id=$1
			ORDER BY (r.id IS NOT DISTINCT FROM c.trace_revision_id OR r.id IS NOT DISTINCT FROM NULLIF($2,'')::uuid) DESC,
			         r.created_at DESC,r.id DESC
			LIMIT 100
		) recent ORDER BY created_at,id`, id, include)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.ListedTraceRevision{}
	for rows.Next() {
		var r domain.ListedTraceRevision
		if err = rows.Scan(&r.ID, &r.AttemptID, &r.NativeManifestSHA256, &r.ConverterRevision, &r.ATIFSchema, &r.ArtifactID, &r.ArtifactSHA256, &r.Coverage, &r.Current); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
func (s *Store) TraceNode(ctx context.Context, trace, key string) (n domain.TraceNode, err error) {
	err = s.db.QueryRow(ctx, `SELECT node_key,node_order,target_kind,target_ref,step_id,is_error FROM trace_nodes WHERE trace_revision_id=$1 AND node_key=$2`, trace, key).Scan(&n.NodeKey, &n.NodeOrder, &n.TargetKind, &n.TargetRef, &n.StepID, &n.Error)
	return
}

func (s *Store) TraceNodes(ctx context.Context, id string, after int64, limit int, kind string, step int64, onlyErrors bool) ([]domain.TraceNode, error) {
	start := time.Now()
	defer func() { observability.Default.TraceQuery.Observe(time.Since(start).Seconds()) }()
	var exists bool
	if err := s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM trace_revisions WHERE id=$1)`, id).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, pgx.ErrNoRows
	}
	rows, err := s.db.Query(ctx, `SELECT node_key,node_order,target_kind,target_ref,step_id,is_error FROM trace_nodes WHERE trace_revision_id=$1 AND node_order>$2 AND ($4='' OR target_kind=$4) AND ($5=0 OR step_id=$5) AND (NOT $6 OR is_error) ORDER BY node_order LIMIT $3`, id, after, limit, kind, step, onlyErrors)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.TraceNode{}
	for rows.Next() {
		var n domain.TraceNode
		if err = rows.Scan(&n.NodeKey, &n.NodeOrder, &n.TargetKind, &n.TargetRef, &n.StepID, &n.Error); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}
func domainTraceID(r domain.TraceRevision) string {
	return traceUUID(fmt.Sprintf("%s/%s/%s/%s/%s", r.AttemptID, r.NativeManifestSHA256, r.ConverterRevision, r.ArtifactSHA256, r.Coverage))
}
