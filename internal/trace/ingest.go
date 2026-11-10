// Package trace imports controlled spool files through the transactional store.
package trace

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"agentcontrolplane/internal/artifacts"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/observability"
	"agentcontrolplane/internal/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Candidate struct {
	Artifact   domain.ArtifactV2 `json:"artifact"`
	SourcePath string            `json:"source_path"`
	Name       string            `json:"name"`
}
type Manifest struct {
	Schema          string               `json:"schema"`
	AttemptID       string               `json:"attempt_id"`
	Converter       string               `json:"converter_revision"`
	ATIFSchema      string               `json:"atif_schema"`
	NativeDelivery  string               `json:"native_delivery"`
	Coverage        string               `json:"coverage"`
	Reasons         []string             `json:"reasons"`
	Sources         []domain.TraceSource `json:"sources"`
	Artifacts       []Candidate          `json:"artifacts"`
	TraceArtifactID string               `json:"trace_artifact_id"`
	GuardrailEvents []json.RawMessage    `json:"guardrail_events"`
}
type Importer struct {
	Pool *pgxpool.Pool
	Root string
}

func readJSON(root, path string, limit int64, v any) error {
	f, e := artifacts.OpenControlled(root, path)
	if e != nil {
		return e
	}
	defer f.Close()
	data, e := io.ReadAll(io.LimitReader(f, limit+1))
	if e != nil {
		return e
	}
	if int64(len(data)) > limit {
		return artifacts.ErrLimit
	}
	return domain.DecodeStrict(data, v)
}

// ImportClosed runs only after independent stop confirmation. Source problems
// create partial evidence; SQL failures return for retry without losing spool.
func (i Importer) ImportClosed(ctx context.Context, attempt string) ([]domain.ArtifactV2, string, error) {
	return i.ImportManifest(ctx, attempt, "shared/collection.json")
}

// ImportManifest also accepts an explicit later collection/conversion snapshot.
// Existing revisions remain immutable; this method is internal, never HTTP.
func (i Importer) ImportManifest(ctx context.Context, attempt, manifestPath string) ([]domain.ArtifactV2, string, error) {
	var m Manifest
	if !strings.HasPrefix(manifestPath, "shared/") {
		return nil, "", artifacts.ErrUnsafe
	}
	err := readJSON(i.Root, manifestPath, 2*1024*1024, &m)
	if errors.Is(err, artifacts.ErrNotFound) {
		return i.recoverPartial(ctx, attempt)
	}
	if err != nil {
		return nil, "", fmt.Errorf("%w: invalid collection manifest", store.ErrTraceBatch)
	}
	if m.Schema != "acp.collection/1" || m.AttemptID != attempt || m.Converter == "" || len(m.Converter) > 200 || len(m.Sources) > 512 || len(m.Artifacts) > 1024 || !domain.OneOf(m.Coverage, "complete", "gapped", "unavailable") || m.NativeDelivery != "terminal" {
		return nil, "", store.ErrTraceBatch
	}
	total, rawTotal, spoolTotal := int64(0), int64(0), int64(0)
	seen := map[string]bool{}
	var traceArtifact domain.ArtifactV2
	for _, c := range m.Artifacts {
		a := c.Artifact
		if !a.Valid() || a.Owner != (domain.Owner{Kind: "attempt", ID: attempt}) || a.Path != "published/"+a.ID || seen[a.ID] || !strings.HasPrefix(c.SourcePath, "shared/snapshots/") {
			return nil, "", store.ErrTraceBatch
		}
		seen[a.ID] = true
		total += a.Size
		if a.Role == "raw_trace" {
			rawTotal += a.Size
		}
		if a.ID == m.TraceArtifactID {
			traceArtifact = a
		}
	}
	for _, s := range m.Sources {
		if !(strings.HasPrefix(s.Path, "shared/snapshots/") || strings.HasPrefix(s.Path, "shared/spool/")) || s.ByteLength < 0 {
			return nil, "", store.ErrTraceBatch
		}
		spoolTotal += s.ByteLength
	}
	if total > domain.MaxRunBytes || rawTotal > domain.MaxRawTraceBytes || spoolTotal > domain.MaxRawTraceBytes {
		return nil, "", artifacts.ErrLimit
	}
	observability.Default.SpoolBytes.Set(float64(spoolTotal))
	if traceArtifact.ID == "" || !domain.OneOf(traceArtifact.Role, "atif", "trace_manifest") {
		return nil, "", store.ErrTraceBatch
	}
	published := []domain.ArtifactV2{}
	for _, c := range m.Artifacts {
		a := c.Artifact
		a.State = "published"
		if err = artifacts.Publish(i.Root, c.SourcePath, a); err == nil {
			err = store.RegisterArtifact(ctx, i.Pool, a)
		}
		if err != nil {
			observability.Default.ArtifactFailures.Inc()
			return published, "", err
		}
		published = append(published, a)
	}
	for n := range m.Sources {
		if err = i.Source(ctx, attempt, &m.Sources[n], true); err != nil {
			return published, "", err
		}
	}
	var nodes []domain.TraceNode
	nodes, err = Nodes(i.Root, traceArtifact.Path)
	if err != nil {
		return published, "", fmt.Errorf("%w: invalid trace index source", store.ErrTraceBatch)
	}
	raw, _ := domain.NativeTraceManifest(m.Sources, published)
	r := domain.TraceRevision{AttemptID: attempt, NativeManifestSHA256: domain.SHA256(raw), ConverterRevision: m.Converter, ATIFSchema: m.ATIFSchema, ArtifactID: traceArtifact.ID, ArtifactSHA256: traceArtifact.SHA256}
	r, err = store.SealTrace(ctx, i.Pool, r, m.Sources, published, nodes, m.Coverage)
	return published, r.Coverage, err
}

func (i Importer) recoverPartial(ctx context.Context, attempt string) ([]domain.ArtifactV2, string, error) {
	st := store.New(i.Pool)
	if _, err := os.Stat(i.Root); errors.Is(err, os.ErrNotExist) {
		return nil, "unavailable", st.CollectionStatus(ctx, attempt, "partial", "unavailable", "missing_collection_manifest")
	}
	// The writer is stopped, but a worker crash or DB outage may have left
	// complete durable lines beyond the last committed offset. Drain them before
	// sealing partial evidence; this never invents a closed native boundary.
	if err := i.PlatformSpool(ctx, attempt, true); err != nil {
		return nil, "", err
	}
	offsets, err := st.TraceOffsets(ctx, attempt)
	if err != nil {
		return nil, "", err
	}
	raw, err := domain.CanonicalJSON(map[string]any{"schema": "acp.collection/1", "attempt_id": attempt, "source_offsets": offsets, "reason": "missing_closed_manifest", "guardrail_events": []any{}})
	if err != nil {
		return nil, "", err
	}
	hash := domain.SHA256(raw)
	id := uuid.NewSHA1(uuid.NameSpaceOID, []byte(attempt+"/recovery/"+hash)).String()
	source, err := artifacts.WriteRecoverySnapshot(i.Root, id, raw)
	if err != nil {
		return nil, "", err
	}
	a := domain.ArtifactV2{ID: id, Owner: domain.Owner{Kind: "attempt", ID: attempt}, Role: "trace_manifest", Path: "published/" + id, Size: int64(len(raw)), SHA256: hash, State: "published", RedactionVersion: "acp-redaction-1"}
	if err = artifacts.Publish(i.Root, source, a); err == nil {
		err = store.RegisterArtifact(ctx, i.Pool, a)
	}
	if err != nil {
		observability.Default.ArtifactFailures.Inc()
		return nil, "", err
	}
	sources := []domain.TraceSource{}
	native := []domain.ArtifactV2{a}
	manifest, _ := domain.NativeTraceManifest(sources, native)
	r := domain.TraceRevision{AttemptID: attempt, NativeManifestSHA256: domain.SHA256(manifest), ConverterRevision: "acp-partial-1", ATIFSchema: "unavailable", ArtifactID: id, ArtifactSHA256: hash}
	r, err = store.SealTrace(ctx, i.Pool, r, sources, native, nil, "unavailable")
	return native, r.Coverage, err
}

// PlatformSpool is shared by live polling and stopped-owner recovery. Only the
// three platform writers are allowed; native evidence needs its own manifest.
func (i Importer) PlatformSpool(ctx context.Context, attempt string, stopped bool) error {
	files, err := os.ReadDir(filepath.Join(i.Root, "shared", "spool"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(files) > 3 {
		return artifacts.ErrLimit
	}
	for _, file := range files {
		name := file.Name()
		if !domain.OneOf(name, "agent.jsonl", "verifier.jsonl", "supervisor.jsonl") {
			return artifacts.ErrUnsafe
		}
		writer := strings.TrimSuffix(name, ".jsonl")
		src := domain.TraceSource{SourceID: "platform:" + writer + ":epoch-1", Identity: "platform:" + writer + ":epoch-1", Path: "shared/spool/" + name}
		if err = i.Source(ctx, attempt, &src, false); err != nil {
			return err
		}
		if stopped && src.Truncated {
			if err = store.New(i.Pool).TraceProblem(ctx, attempt, src.SourceID, src.Identity, "truncated"); err != nil {
				return err
			}
		}
	}
	return nil
}

// Source checks identity and committed prefix before reading any new complete
// line. The last partial line is never acknowledged. No local offset is saved.
func (i Importer) Source(ctx context.Context, attempt string, s *domain.TraceSource, closed bool) error {
	identity := s.Identity
	for range 3 {
		if err := ctx.Err(); err != nil {
			return err
		}
		s.Identity = identity
		err := i.source(ctx, attempt, s, closed)
		if !errors.Is(err, store.ErrTraceOffsetAdvanced) {
			return err
		}
	}
	// Keep persistent contention retryable without poisoning source completeness.
	return store.ErrTraceOffsetAdvanced
}

func (i Importer) source(ctx context.Context, attempt string, s *domain.TraceSource, closed bool) error {
	st := store.New(i.Pool)
	problem := func(reason string) error { return st.TraceProblem(ctx, attempt, s.SourceID, s.Identity, reason) }
	f, err := artifacts.OpenControlled(i.Root, s.Path)
	if err != nil {
		return problem("missing")
	}
	defer f.Close()
	physical, err := fileIdentity(f)
	if err != nil {
		return err
	}
	s.Identity += "/" + physical
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.Size() > domain.MaxRawTraceBytes {
		return problem("quota_exceeded")
	}
	offsets, err := st.TraceOffsets(ctx, attempt)
	if err != nil {
		return err
	}
	var offset domain.TraceOffset
	for _, o := range offsets {
		if o.SourceID == s.SourceID {
			offset = o
		}
	}
	if offset.Identity != "" && !(offset.Problem == "missing" && offset.ByteOffset == 0) && (offset.Identity != s.Identity || info.Size() < offset.ByteOffset) {
		return problem("replaced")
	}
	if closed {
		h := sha256.New()
		n, e := io.CopyBuffer(h, io.LimitReader(f, domain.MaxRawTraceBytes+1), make([]byte, 64*1024))
		if e != nil {
			return e
		}
		if n != s.ByteLength || hex.EncodeToString(h.Sum(nil)) != s.SHA256 {
			return problem("integrity_conflict")
		}
		if _, err = f.Seek(0, 0); err != nil {
			return err
		}
	}
	prefix := sha256.New()
	if _, err = io.CopyN(prefix, f, offset.ByteOffset); err != nil {
		return problem("replaced")
	}
	if offset.ByteOffset > 0 && hex.EncodeToString(prefix.Sum(nil)) != offset.SHA256 {
		return problem("replaced")
	}
	startOffset := offset.ByteOffset
	if offset.ByteOffset > 0 {
		missing, err := st.TracePayloadsMissing(ctx, attempt, s.SourceID)
		if err != nil {
			return err
		}
		if missing {
			// Schema 9 retained only JSONB. Replaying the verified old prefix fills
			// canonical bytes without rewriting event hashes or advancing offsets.
			if _, err = f.Seek(0, 0); err != nil {
				return err
			}
			prefix.Reset()
			startOffset = 0
		}
	}
	reader := bufio.NewReaderSize(f, domain.MaxTraceInlineBytes+1)
	batch := domain.TraceBatch{AttemptID: attempt, SourceID: s.SourceID, Identity: s.Identity, StartOffset: startOffset, EndOffset: startOffset}
	type boundary struct {
		offset int64
		hash   string
	}
	boundaries := []boundary{}
	bytes := 0
	stopped := false
	commit := func() error {
		batch.PrefixSHA256 = hex.EncodeToString(prefix.Sum(nil))
		_, e := store.AppendTraceBatch(ctx, i.Pool, batch)
		var invalid *store.InvalidTraceEventError
		if errors.As(e, &invalid) && invalid.Index > 0 {
			// PostgreSQL remains authoritative for numeric expansion and other
			// data constraints. The failed transaction persisted nothing; salvage
			// only the known good prefix, with its own exact file boundary.
			valid := batch
			valid.Events = batch.Events[:invalid.Index]
			valid.EndOffset = boundaries[invalid.Index-1].offset
			valid.PrefixSHA256 = boundaries[invalid.Index-1].hash
			if _, prefixErr := store.AppendTraceBatch(ctx, i.Pool, valid); prefixErr != nil {
				e = prefixErr
			}
		}
		if errors.Is(e, store.ErrTraceBatch) {
			stopped = true
			return problem("invalid_event")
		}
		if errors.Is(e, store.ErrTraceConflict) {
			stopped = true
			return problem("integrity_conflict")
		}
		if e != nil {
			return e
		}
		batch.Events = nil
		boundaries = nil
		batch.StartOffset = batch.EndOffset
		bytes = 0
		return nil
	}
	invalid := func() error {
		if len(batch.Events) > 0 {
			if err := commit(); err != nil {
				return err
			}
			if stopped {
				return nil
			}
		}
		return problem("invalid_event")
	}
	for {
		line, readErr := reader.ReadSlice('\n')
		if readErr != nil {
			if errors.Is(readErr, bufio.ErrBufferFull) {
				return invalid()
			}
			if !errors.Is(readErr, io.EOF) {
				return readErr
			}
			if len(batch.Events) > 0 || offset.Identity == "" {
				if err = commit(); err != nil {
					return err
				}
				if stopped {
					return nil
				}
			}
			s.Truncated = s.Truncated || len(line) > 0
			if closed && s.Truncated {
				return problem("truncated")
			}
			if closed {
				return problem("")
			}
			return nil
		}
		var event map[string]json.RawMessage
		if len(line) > domain.MaxTraceInlineBytes || domain.DecodeStrict(line, &event) != nil {
			return invalid()
		}
		var aid, sid, schema string
		var seq int64
		if json.Unmarshal(event["attempt_id"], &aid) != nil || json.Unmarshal(event["source_id"], &sid) != nil || json.Unmarshal(event["schema"], &schema) != nil || json.Unmarshal(event["source_seq"], &seq) != nil || aid != attempt || sid != s.SourceID || schema != "acp.trace/1" || seq < 0 {
			return invalid()
		}
		canonical, e := domain.CanonicalJSON(json.RawMessage(line))
		if e != nil {
			return invalid()
		}
		ev := domain.TraceEvent{AttemptID: attempt, SourceID: s.SourceID, SourceSeq: seq, SHA256: domain.SHA256(canonical), Payload: canonical}
		if store.ValidateTraceEvent(ev) != nil {
			return invalid()
		}
		raw, _ := json.Marshal(ev)
		if len(batch.Events) >= domain.MaxTraceBatchEvents || bytes+len(raw) > domain.MaxTraceBatchBytes {
			if err = commit(); err != nil {
				return err
			}
			if stopped {
				return nil
			}
		}
		prefix.Write(line)
		batch.EndOffset += int64(len(line))
		batch.Events = append(batch.Events, ev)
		boundaries = append(boundaries, boundary{batch.EndOffset, hex.EncodeToString(prefix.Sum(nil))})
		bytes += len(raw)
		if batch.StartOffset < offset.ByteOffset && batch.EndOffset == offset.ByteOffset {
			// Keep the legacy replay separate from fresh data, so it cannot be
			// mistaken for a competing reader's partially overlapping batch.
			if err = commit(); err != nil {
				return err
			}
			if stopped {
				return nil
			}
		}
	}
}

// Nodes is a rebuildable projection of the sealed ATIF artifact. It cannot be
// edited separately, and target keys never depend on import time or pagination.
func Nodes(root, path string) ([]domain.TraceNode, error) {
	type guardrail struct {
		ID   string `json:"event_id"`
		Kind string `json:"kind"`
	}
	type observation struct {
		Results []struct {
			CallID string `json:"source_call_id"`
			Extra  struct {
				Success *bool `json:"success"`
				IsError bool  `json:"is_error"`
			} `json:"extra"`
		} `json:"results"`
	}
	type tool struct {
		ID string `json:"tool_call_id"`
	}
	type step struct {
		ID          int64       `json:"step_id"`
		Calls       []tool      `json:"tool_calls"`
		Count       *int        `json:"llm_call_count"`
		Observation observation `json:"observation"`
		Extra       struct {
			RequestID string `json:"request_id"`
		} `json:"extra"`
	}
	type trajectory struct {
		ID         string            `json:"trajectory_id"`
		Session    string            `json:"session_id"`
		Steps      []step            `json:"steps"`
		Children   []json.RawMessage `json:"subagent_trajectories"`
		Schema     string            `json:"schema"`
		Attempt    string            `json:"attempt_id"`
		Guardrails []guardrail       `json:"guardrail_events"`
		Extra      struct {
			Guardrails []guardrail `json:"guardrail_events"`
		} `json:"extra"`
	}
	f, err := artifacts.OpenControlled(root, path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, domain.MaxRawTraceBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > domain.MaxRawTraceBytes {
		return nil, artifacts.ErrLimit
	}
	out := []domain.TraceNode{}
	seen := map[string]bool{}
	var walk func([]byte) error
	walk = func(raw []byte) error {
		var tr trajectory
		if json.Unmarshal(raw, &tr) != nil || len(tr.Steps) == 0 && tr.Schema != "acp.collection/1" {
			return errors.New("invalid ATIF index source")
		}
		if tr.ID == "" {
			tr.ID = tr.Session
		}
		if tr.ID == "" && tr.Schema == "acp.collection/1" {
			tr.ID = tr.Attempt
		}
		if tr.ID == "" {
			return errors.New("missing trajectory identity")
		}
		for _, step := range tr.Steps {
			if step.ID <= 0 {
				return store.ErrTraceBatch
			}
			add := func(kind, call string) error {
				ref := domain.TargetRef{TrajectoryID: tr.ID, StepID: strconv.FormatInt(step.ID, 10), CallID: call}
				target, _ := domain.CanonicalJSON(ref)
				if len(target) > 1024 {
					return artifacts.ErrLimit
				}
				key := domain.SHA256(append([]byte(kind+":"), target...))
				if seen[key] {
					return store.ErrTraceConflict
				}
				seen[key] = true
				// Native observation extras remain authoritative for error classification.
				hasError := false
				for _, result := range step.Observation.Results {
					if (call == "" || result.CallID == call) && (result.Extra.IsError || result.Extra.Success != nil && !*result.Extra.Success) {
						hasError = true
					}
				}
				out = append(out, domain.TraceNode{NodeKey: key, NodeOrder: int64(len(out)), TargetKind: kind, TargetRef: target, StepID: step.ID, Error: hasError})
				return nil
			}
			if err := add("step", ""); err != nil {
				return err
			}
			if step.Count != nil && *step.Count == 1 {
				call := step.Extra.RequestID
				if call == "" {
					call = "atif-step:" + strconv.FormatInt(step.ID, 10)
				}
				if err := add("model_call", call); err != nil {
					return err
				}
			}
			for _, c := range step.Calls {
				if c.ID == "" {
					return store.ErrTraceBatch
				}
				if err := add("tool_call", c.ID); err != nil {
					return err
				}
			}
			if len(out) > 100000 {
				return artifacts.ErrLimit
			}
		}
		for _, g := range append(tr.Guardrails, tr.Extra.Guardrails...) {
			if g.ID == "" {
				return store.ErrTraceBatch
			}
			ref, _ := domain.CanonicalJSON(domain.TargetRef{TrajectoryID: tr.ID, StepID: "0", EventID: g.ID})
			if len(ref) > 1024 {
				return artifacts.ErrLimit
			}
			key := domain.SHA256(append([]byte("guardrail_event:"), ref...))
			if seen[key] {
				return store.ErrTraceConflict
			}
			seen[key] = true
			out = append(out, domain.TraceNode{NodeKey: key, NodeOrder: int64(len(out)), TargetKind: "guardrail_event", TargetRef: ref})
		}
		for _, c := range tr.Children {
			if err := walk(c); err != nil {
				return err
			}
		}
		return nil
	}
	err = walk(data)
	return out, err
}

func OwnerRoot(dataRoot, deployment string, owner domain.Owner) (string, error) {
	if !owner.Valid() || deployment == "" || strings.ContainsAny(deployment, "/\\:") || deployment == ".." || !filepath.IsAbs(dataRoot) {
		return "", fmt.Errorf("unsafe evidence owner")
	}
	return filepath.Join(dataRoot, deployment, owner.Kind, owner.ID), nil
}

// Compile-time reminder that ingestion keeps a descriptor, not file contents.
var _ io.ReadSeeker = (*os.File)(nil)
