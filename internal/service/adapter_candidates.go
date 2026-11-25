package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/queue"
	"agentcontrolplane/internal/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
)

func (s *Service) enrollAssistant(ctx context.Context, tx pgx.Tx, id, input string, c domain.ProfileConfigV2) error {
	token := store.MeterToken(s.meterKey, s.deployment(), store.MeterOwner{Kind: "assistant", ID: id}, input)
	_, err := tx.Exec(ctx, `INSERT INTO usage_sessions(owner_kind,owner_id,token_hash,provider,account_ref,model,effort,wire,route) VALUES('assistant',$1,$2,$3,$4,$5,$6,'chat',$7)`, id, domain.SHA256([]byte(token)), c.Provider, c.CredentialRef, c.Model, c.ModelParameters.ReasoningEffort, c.Metering)
	return err
}
func (s *Service) createAdaptation(ctx context.Context, key string, in AnalysisInput) (AcceptedResponse[AnalysisAccepted], error) {
	var empty AcceptedResponse[AnalysisAccepted]
	if filepath.IsAbs(in.SourcePath) && s.AdapterSourceRoot != "" {
		relative, e := filepath.Rel(s.AdapterSourceRoot, in.SourcePath)
		if e != nil {
			return empty, problem(422, "invalid_source_path", "源码位置不在配置的根目录下。")
		}
		in.SourcePath = filepath.ToSlash(relative)
	}
	if in.Target == "" {
		in.Target = filepath.Base(filepath.FromSlash(in.SourcePath))
	}
	if in.TargetKind != "agent" || !safeSourceLocation(in.SourcePath) || in.AssessmentID != "" || in.Parent != "" || len(in.Samples) != 0 || utf8.RuneCountInString(in.Question) > 1000 || in.ParentCandidate != "" && !domain.ValidID(in.ParentCandidate) {
		return empty, problem(422, "invalid_adapter_input", "提供已配置源码根下的相对目录、CLI 名称和可选父修订。")
	}
	in.Question = domain.RedactBadCaseText(strings.TrimSpace(in.Question), s.meterKey, s.DataRoot)
	return idempotent(s, ctx, "POST /api/v2/assistant-runs@"+s.deployment(), key, in, func(tx pgx.Tx) (AnalysisAccepted, error) {
		var out AnalysisAccepted
		var native, inventoryReady bool
		err := tx.QueryRow(ctx, `SELECT coalesce(bool_or(lower(name)=lower($2)),false),count(*)>0 FROM harbor_catalog_entries WHERE deployment=$1 AND source='harbor' AND kind='agent' AND version='0.25.0'`, s.deployment(), in.Target).Scan(&native, &inventoryReady)
		if err != nil {
			return out, err
		}
		if !inventoryReady && s.HarborImage != "" && !domain.OneOf(in.Target, "patchloop", "codex", "fake", "nop", "oracle") {
			var agents []HarborEntry
			if s.HarborBridge == nil {
				return out, problem(503, "harbor_catalog_unavailable", "无法查询当前 Harbor 的内置 agent。")
			}
			if err = s.HarborBridge(ctx, map[string]any{"action": "agents"}, &agents); err != nil {
				return out, problem(503, "harbor_catalog_unavailable", "无法查询当前 Harbor 的内置 agent。")
			}
			for _, a := range agents {
				if strings.EqualFold(a.Name, in.Target) {
					native = true
					break
				}
			}
		}
		if native || domain.OneOf(in.Target, "patchloop", "codex", "fake", "nop", "oracle") {
			return out, problem(409, "use_harbor_catalog", "该 agent 已有适配，请在 Harbor 目录中选择。")
		}
		if !domain.CandidateName(in.Target) {
			return out, problem(422, "invalid_target", "CLI 名称使用小写字母、数字和短横线。")
		}
		if s.AdapterSourceRoot == "" {
			return out, problem(422, "source_root_unavailable", "部署未配置源码根目录。")
		}
		if in.ParentCandidate != "" {
			var exists bool
			err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM adapter_candidates c JOIN adapter_inputs i ON i.run_id=c.generation_id WHERE c.id=$1 AND c.deployment=$2 AND c.target=$3 AND i.source_path=$4)`, in.ParentCandidate, s.deployment(), in.Target, in.SourcePath).Scan(&exists)
			if err != nil {
				return out, err
			}
			if !exists {
				return out, problem(422, "invalid_parent", "父修订与当前部署、源码位置或目标不匹配。")
			}
		}
		profile, err := s.analysisProfile(ctx, store.New(tx))
		if err != nil {
			return out, err
		}
		out = AnalysisAccepted{uuid.NewString(), "queued"}
		raw, err := domain.CanonicalJSON([]any{in, profile.ConfigSHA256, s.AssistantImage, s.AdapterDataset, s.AdapterCase, assistantRequestLimit})
		if err != nil {
			return out, err
		}
		hash := domain.SHA256(raw)
		job, err := s.Queue.InsertTx(ctx, tx, queue.AnalysisArgs{ID: out.ID}, &river.InsertOpts{Queue: queue.AssistantQueue(s.deployment())})
		if err != nil {
			return out, err
		}
		_, err = tx.Exec(ctx, `INSERT INTO assistant_runs(id,mode,deployment_id,manifest_sha256,question,sample_ids,input_sha256,image,profile_id,profile_sha256,request_limit,river_job_id) VALUES($1,'adapt',$2,'',$3,'[]',$4,$5,$6,$7,$8,$9)`, out.ID, s.deployment(), in.Question, hash, s.AssistantImage, profile.ID, profile.ConfigSHA256, assistantRequestLimit, job.Job.ID)
		if err != nil {
			return out, err
		}
		_, err = tx.Exec(ctx, `INSERT INTO adapter_inputs(run_id,source_path,target,parent_id,dataset_id,case_id) VALUES($1,$2,$3,NULLIF($4,'')::uuid,NULLIF($5,'')::uuid,$6)`, out.ID, in.SourcePath, in.Target, in.ParentCandidate, s.AdapterDataset, s.AdapterCase)
		if err != nil {
			return out, err
		}
		return out, s.enrollAssistant(ctx, tx, out.ID, hash, profile.Config)
	})
}
func adaptReason(err error) string {
	if domain.OneOf(err.Error(), "source_changed", "source_snapshot_mismatch", "source_root_unavailable", "source_path_unavailable", "source_has_no_supported_text", "invalid_source_path", "source_entry_limit", "source_size_limit") {
		return err.Error()
	}
	return "source_snapshot_unavailable"
}

type adapterConfig struct {
	Schema      string            `json:"schema"`
	InputSHA    string            `json:"input_sha256"`
	Target      string            `json:"target"`
	Question    string            `json:"question"`
	Bundle      string            `json:"bundle_sha256"`
	Model       string            `json:"model"`
	Effort      string            `json:"effort"`
	Limit       int               `json:"request_limit"`
	ParentFiles map[string]string `json:"parent_files,omitempty"`
	Parent      *adapterParent    `json:"parent_evidence,omitempty"`
}

type adapterParent struct {
	Reason   string        `json:"reason,omitempty"`
	Attempt  string        `json:"attempt_id,omitempty"`
	State    string        `json:"attempt_state,omitempty"`
	ProofSHA string        `json:"proof_sha256,omitempty"`
	Proof    *AdapterProof `json:"proof,omitempty"`
}

func (s *Service) prepareAdaptation(ctx context.Context, tx pgx.Tx, j analysisJob) (string, error) {
	var location, parent string
	cfg := adapterConfig{Schema: "acp.adapt/1", InputSHA: j.Input, Question: j.Question, Model: j.Model, Effort: j.Effort, Limit: j.Limit}
	err := tx.QueryRow(ctx, `SELECT source_path,target,coalesce(parent_id::text,'') FROM adapter_inputs WHERE run_id=$1`, j.ID).Scan(&location, &cfg.Target, &parent)
	if err != nil {
		return "", err
	}
	if parent != "" {
		previous := new(adapterParent)
		err = tx.QueryRow(ctx, `SELECT c.files,c.reason,coalesce(c.attempt_id::text,''),coalesce(a.state,''),c.proof_sha,c.proof FROM adapter_candidates c LEFT JOIN attempts a ON a.id=c.attempt_id WHERE c.id=$1 AND c.deployment=$2`, parent, s.deployment()).Scan(&cfg.ParentFiles, &previous.Reason, &previous.Attempt, &previous.State, &previous.ProofSHA, &previous.Proof)
		if err != nil {
			return "", err
		}
		cfg.Parent = previous
		for n := range cfg.ParentFiles {
			if strings.HasPrefix(n, "source/") || n == "unsupported.txt" {
				delete(cfg.ParentFiles, n)
			}
		}
	}
	return freezeAdapterInput(s.analysisDir(s.DataRoot, j.ID), s.AdapterSourceRoot, location, cfg)
}

func freezeAdapterInput(root, sourceRoot, location string, cfg adapterConfig) (string, error) {
	if err := os.MkdirAll(filepath.Join(root, "output"), 0700); err != nil {
		return "", err
	}
	input := filepath.Join(root, "input")
	if _, err := os.Lstat(input); err == nil {
		// The atomic rename can survive a worker crash just before the database
		// commits launch intent. A retry belongs to the already captured source.
		return frozenAdapterInput(input, cfg.InputSHA)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	source, err := snapshotSource(sourceRoot, location)
	if err != nil {
		return "", err
	}
	cfg.Bundle = domain.TreeSHA(source.Files)
	temp, err := os.MkdirTemp(root, ".source-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(temp)
	for n, v := range map[string]any{"config.json": cfg, "source.json": source} {
		data, e := json.Marshal(v)
		if e != nil {
			return "", e
		}
		if e = os.WriteFile(filepath.Join(temp, n), data, 0600); e != nil {
			return "", e
		}
	}
	if err = os.Rename(temp, input); err != nil {
		if _, existing := os.Lstat(input); existing == nil {
			return frozenAdapterInput(input, cfg.InputSHA)
		}
		return "", err
	}
	return cfg.Bundle, nil
}

func frozenAdapterInput(input, inputSHA string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(input, "config.json"))
	var cfg adapterConfig
	if err != nil || json.Unmarshal(raw, &cfg) != nil || cfg.InputSHA != inputSHA || cfg.Schema != "acp.adapt/1" {
		return "", errAdapterSnapshot
	}
	_, err = readAdapterSource(input, cfg.Bundle)
	return cfg.Bundle, err
}

type FileDigest struct {
	Path string `json:"path"`
	SHA  string `json:"sha256"`
}
type CandidateInventory struct {
	Source   []FileDigest `json:"source"`
	Excluded []string     `json:"excluded"`
	Bridge   string       `json:"bridge"`
}
type CandidateChange struct {
	Path   string  `json:"path"`
	Before *string `json:"before,omitempty"`
	After  *string `json:"after,omitempty"`
}
type AdapterCandidate struct {
	VerificationKind string             `json:"verification_kind"`
	GenerationID     string             `json:"generation_id"`
	ID               string             `json:"id"`
	Target           string             `json:"target"`
	Parent           string             `json:"parent_id,omitempty"`
	SourcePath       string             `json:"source_path"`
	State            string             `json:"state"`
	Reason           string             `json:"reason,omitempty"`
	SourceSHA        string             `json:"source_sha256"`
	SHA              string             `json:"candidate_sha256"`
	ConfigSHA        string             `json:"config_sha256,omitempty"`
	ProofSHA         string             `json:"proof_sha256,omitempty"`
	Proof            *AdapterProof      `json:"proof,omitempty"`
	Experiment       string             `json:"experiment_id,omitempty"`
	Attempt          string             `json:"attempt_id,omitempty"`
	Profile          string             `json:"profile_id,omitempty"`
	Files            []FileDigest       `json:"files"`
	Changes          []CandidateChange  `json:"changes"`
	Inventory        CandidateInventory `json:"inventory"`
	Created          time.Time          `json:"created_at"`
}

func inventory(files map[string]string) []FileDigest {
	items := make([]FileDigest, 0, len(files))
	for p, v := range files {
		items = append(items, FileDigest{p, domain.SHA256([]byte(v))})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Path < items[j].Path })
	return items
}
func readGuestDraft(root string) (map[string]string, error) {
	out := map[string]string{}
	parent, err := os.OpenRoot(filepath.Dir(root))
	if err != nil {
		return out, err
	}
	defer parent.Close()
	info, err := parent.Lstat(filepath.Base(root))
	if err != nil || !info.IsDir() {
		return out, errors.New("invalid_candidate_directory")
	}
	dir, err := parent.OpenRoot(filepath.Base(root))
	if err != nil {
		return out, err
	}
	defer dir.Close()
	current, err := dir.Stat(".")
	if err != nil || !os.SameFile(info, current) {
		return out, errors.New("candidate_directory_changed")
	}
	total := 0
	var walk func(string) error
	walk = func(rel string) error {
		f, e := dir.Open(rel)
		if e != nil {
			return e
		}
		defer f.Close()
		entries, e := f.ReadDir(66)
		if e != nil && e != io.EOF || len(entries) > 64 {
			return errors.New("invalid_candidate_entries")
		}
		for _, d := range entries {
			n := filepath.ToSlash(filepath.Join(rel, d.Name()))
			i, e := dir.Lstat(n)
			if e != nil || !domain.PackagePath(n) || i.Mode()&os.ModeSymlink != 0 {
				return errors.New("invalid_candidate_path")
			}
			if i.IsDir() && (n == "guest" || strings.HasPrefix(n, "guest/")) {
				if e = walk(n); e != nil {
					return e
				}
				continue
			}
			if !i.Mode().IsRegular() || len(out) >= 64 || i.Size() > domain.CandidateBytes || !(n == "adapter.json" || n == "unsupported.txt" || strings.HasPrefix(n, "guest/")) {
				return errors.New("invalid_candidate_file")
			}
			total += int(i.Size())
			if total > domain.CandidateBytes {
				return errors.New("candidate_size_limit")
			}
			raw, e := dir.ReadFile(n)
			if e != nil || !utf8.Valid(raw) || credentialLiteral.Match(raw) {
				return errors.New("invalid_candidate_content")
			}
			out[n] = string(raw)
		}
		return nil
	}
	return out, walk(".")
}

var errAdapterSnapshot = errors.New("source_snapshot_mismatch")

func readAdapterSource(input, bundle string) (sourceSnapshot, error) {
	var src sourceSnapshot
	raw, err := os.ReadFile(filepath.Join(input, "source.json"))
	if errors.Is(err, os.ErrNotExist) {
		return src, errAdapterSnapshot
	}
	if err != nil {
		return src, err
	}
	if json.Unmarshal(raw, &src) != nil || len(src.Files) == 0 || domain.TreeSHA(src.Files) != bundle {
		return src, errAdapterSnapshot
	}
	return src, nil
}

func (s *Service) sealAdapter(ctx context.Context, tx pgx.Tx, j analysisJob) error {
	root := s.analysisDir(s.DataRoot, j.ID)
	src, err := readAdapterSource(filepath.Join(root, "input"), j.Bundle)
	if err != nil {
		return err
	}
	var target string
	var cfg domain.ProfileConfigV2
	if err = tx.QueryRow(ctx, `SELECT i.target,p.config_json FROM adapter_inputs i JOIN assistant_runs a ON a.id=i.run_id JOIN agent_profiles p ON p.id=a.profile_id AND p.config_sha256=a.profile_sha256 WHERE a.id=$1`, j.ID).Scan(&target, &cfg); err != nil {
		return err
	}
	files, readErr := readGuestDraft(filepath.Join(root, "output", "candidate"))
	state, reason := "verifying", ""
	var m domain.CLIManifest
	if readErr != nil {
		state, reason = "needs_changes", "invalid_candidate_files"
	} else if v, ok := files["unsupported.txt"]; ok && len(files) == 1 && len(v) > 0 && len(v) <= 2000 {
		state, reason = "unsupported", domain.RedactBadCaseText(v, s.meterKey, s.DataRoot)
	} else if domain.DecodeStrict([]byte(files["adapter.json"]), &m) != nil || m.Name != target {
		state, reason = "needs_changes", "invalid_cli_manifest"
	} else {
		bytes := 0
		for _, v := range files {
			bytes += len(v)
		}
		for _, p := range m.SourceFiles {
			v, ok := src.Files[p]
			bytes += len(v)
			if !ok || bytes > domain.CandidateBytes || len(files) >= 64 {
				state, reason = "needs_changes", "source_member_missing_or_too_large"
				break
			}
			files["source/"+p] = v
		}
	}
	b := domain.CandidateBinding{SourceSHA: j.Bundle, SHA: domain.TreeSHA(files), Files: files}
	cfg.CandidateCLI = &b
	cfg.HarborAgent = nil
	cfg.AgentKind = target
	cfg.PermissionMode = domain.CandidateMode
	cfg.Versions = domain.Versions{Harbor: "0.25.0", Agent: m.Version, Adapter: domain.CandidateBridge}
	cfg.Capabilities = domain.Capabilities{NativeTrace: m.Trace != "", StructuredOutput: true}
	if state == "verifying" && cfg.Validate("real") != nil {
		state, reason = "needs_changes", "invalid_cli_contract"
	}
	if state == "verifying" && (s.AdapterDataset == "" || s.AdapterCase == "") {
		state, reason = "unsupported", "verification_task_unconfigured"
	}
	var frozen []byte
	var hash string
	if state == "verifying" {
		frozen, err = domain.CanonicalJSON(cfg)
		if err != nil {
			return err
		}
		hash = domain.SHA256(frozen)
	}
	_, err = tx.Exec(ctx, `INSERT INTO adapter_candidates(id,generation_id,base_profile,deployment,target,source_sha,candidate_sha,files,inventory,state,reason,profile_config,config_sha) VALUES($1,$1,(SELECT profile_id FROM assistant_runs WHERE id=$1),$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, j.ID, s.deployment(), target, b.SourceSHA, b.SHA, b.Files, CandidateInventory{inventory(src.Files), src.Excluded, domain.CandidateBridge}, state, reason, frozen, hash)
	return err
}
func (s *Service) AdapterCandidate(ctx context.Context, id string) (v AdapterCandidate, err error) {
	if !domain.ValidID(id) {
		return v, problem(422, "invalid_id", "invalid candidate id")
	}
	var current, parent map[string]string
	err = s.Pool.QueryRow(ctx, `SELECT c.verification_kind,c.generation_id,c.id,c.target,i.source_path,coalesce(c.parent_revision::text,i.parent_id::text,''),c.state,c.reason,c.source_sha,c.candidate_sha,c.config_sha,c.proof_sha,c.proof,coalesce(c.experiment_id::text,''),coalesce(c.attempt_id::text,''),coalesce(c.profile_id::text,''),c.inventory,c.created_at,c.files,p.files FROM adapter_candidates c JOIN adapter_inputs i ON i.run_id=c.generation_id LEFT JOIN adapter_candidates p ON p.id=coalesce(c.parent_revision,i.parent_id) WHERE c.id=$1 AND c.deployment=$2`, id, s.deployment()).Scan(&v.VerificationKind, &v.GenerationID, &v.ID, &v.Target, &v.SourcePath, &v.Parent, &v.State, &v.Reason, &v.SourceSHA, &v.SHA, &v.ConfigSHA, &v.ProofSHA, &v.Proof, &v.Experiment, &v.Attempt, &v.Profile, &v.Inventory, &v.Created, &current, &parent)
	if err != nil {
		return v, translate(err)
	}
	if domain.TreeSHA(current) != v.SHA {
		return v, errors.New("candidate integrity mismatch")
	}
	v.Files = inventory(current)
	v.Changes = []CandidateChange{}
	names := map[string]string{}
	for n := range current {
		names[n] = ""
	}
	for n := range parent {
		names[n] = ""
	}
	for _, f := range inventory(names) {
		a, had := parent[f.Path]
		b, has := current[f.Path]
		if had == has && a == b {
			continue
		}
		d := CandidateChange{Path: f.Path}
		if had {
			d.Before = &a
		}
		if has {
			d.After = &b
		}
		v.Changes = append(v.Changes, d)
	}
	return v, nil
}
