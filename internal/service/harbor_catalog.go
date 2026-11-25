package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/store"
	"github.com/jackc/pgx/v5"
)

type HarborEntry struct {
	WireFormats   []string        `json:"wire_formats,omitempty"`
	Prepared      string          `json:"preparation,omitempty"`
	Connectivity  string          `json:"connectivity,omitempty"`
	ResourceState string          `json:"resource_state,omitempty"`
	Unattended    bool            `json:"evaluation_mode_configured,omitempty"`
	Kind          string          `json:"kind"`
	Source        string          `json:"source"`
	Name          string          `json:"name"`
	Version       string          `json:"version"`
	State         string          `json:"state"`
	ID            string          `json:"id,omitempty"`
	Reason        string          `json:"reason,omitempty"`
	Description   string          `json:"description,omitempty"`
	Members       int             `json:"members,omitempty"`
	Options       json.RawMessage `json:"options,omitempty"`
	Credentials   []string        `json:"credentials,omitempty"`
	AdapterSHA    string          `json:"adapter_sha256,omitempty"`
	RefreshedAt   *time.Time      `json:"refreshed_at,omitempty"`
}
type HarborCatalogPage struct {
	Items         []HarborEntry `json:"items"`
	Total         int           `json:"total"`
	HarborVersion string        `json:"harbor_version"`
}
type HarborSelection struct {
	ResolvedRevision string   `json:"resolved_revision,omitempty" maxLength:"256"`
	Source           string   `json:"source" minLength:"1" maxLength:"128"`
	Name             string   `json:"name" minLength:"1" maxLength:"256"`
	Version          string   `json:"version" minLength:"1" maxLength:"128"`
	CaseIDs          []string `json:"case_ids,omitempty" maxItems:"50"`
	Profiles         []string `json:"profile_ids" minItems:"1" maxItems:"2"`
}
type HarborResource struct {
	ImageSources     map[string]string `json:"image_sources,omitempty"`
	ResolvedVerifier string            `json:"resolved_verifier,omitempty"`
	Resolved         string            `json:"resolved,omitempty"`
	Case             string            `json:"case_id"`
	Kind             string            `json:"kind"`
	Key              string            `json:"key"`
	State            string            `json:"state"`
	Reason           string            `json:"reason"`
	Agent            string            `json:"agent,omitempty"`
	Size             *int64            `json:"known_bytes"`
}
type harborAgent struct {
	ID           string                     `json:"id"`
	Name         string                     `json:"name"`
	Version      string                     `json:"version"`
	Harbor       string                     `json:"harbor"`
	Mode         bool                       `json:"mode"`
	Binding      *domain.NativeAgentBinding `json:"binding,omitempty"`
	CandidateSHA string                     `json:"candidate_sha256,omitempty"`
}
type harborMetadata struct {
	Tasks    map[string]json.RawMessage `json:"tasks"`
	Revision string                     `json:"revision"`
	Metrics  json.RawMessage            `json:"metrics,omitempty"`
	Binary   bool                       `json:"binary_reward"`
}
type HarborPreview struct {
	Selection HarborSelection  `json:"selection"`
	Revision  string           `json:"revision"`
	Items     []HarborResource `json:"items"`
	PlanSHA   string           `json:"plan_sha256"`
}
type harborPlan struct {
	Selection HarborSelection `json:"selection"`
	harborMetadata
	Agents        []harborAgent    `json:"agents"`
	Items         []HarborResource `json:"items"`
	Platform      string           `json:"platform"`
	ToolsImage    string           `json:"tools_image"`
	ExecutorImage string           `json:"executor_image"`
}

func (p harborPlan) public() HarborPreview {
	raw, _ := domain.CanonicalJSON(p)
	return HarborPreview{Selection: p.Selection, Revision: p.Revision, Items: p.Items, PlanSHA: domain.SHA256(raw)}
}
func (s *Service) RefreshHarborCatalog(ctx context.Context) error {
	var sources []string
	var failures []error
	refresh := func(source, kind string, in map[string]any) error {
		c, stop := context.WithTimeout(ctx, 80*time.Second)
		defer stop()
		var entries []HarborEntry
		if err := s.HarborBridge(c, in, &entries); err != nil {
			return err
		}
		return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `DELETE FROM harbor_catalog_entries WHERE deployment=$1 AND source=$2 AND kind=$3`, s.deployment(), source, kind); err != nil {
				return err
			}
			for _, entry := range entries {
				if _, err := tx.Exec(ctx, `INSERT INTO harbor_catalog_entries(deployment,source,kind,name,version,entry) VALUES($1,$2,$3,$4,$5,$6)`, s.deployment(), source, kind, entry.Name, entry.Version, entry); err != nil {
					return err
				}
			}
			return nil
		})
	}
	if err := refresh("harbor", "agent", map[string]any{"action": "agents"}); err != nil {
		failures = append(failures, err)
	}
	if err := s.HarborBridge(ctx, map[string]any{"action": "sources"}, &sources); err != nil {
		return errors.Join(append(failures, err)...)
	}
	for _, source := range sources {
		if err := refresh(source, "benchmark", map[string]any{"action": "list", "source": source}); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (s *Service) HarborCatalog(ctx context.Context, kind, search string, offset, limit int) (HarborCatalogPage, error) {
	out := HarborCatalogPage{Items: []HarborEntry{}, HarborVersion: "0.25.0"}
	if !domain.OneOf(kind, "", "agent", "benchmark") || offset < 0 || limit < 1 || limit > 200 {
		return out, problem(422, "invalid_input", "invalid catalog filter")
	}
	rows, err := s.Pool.Query(ctx, `SELECT entry,refreshed_at FROM harbor_catalog_entries WHERE deployment=$1 AND ($2='' OR kind=$2) AND position(lower($3) in lower(name||' '||source||' '||version))>0 ORDER BY kind,source,name,version`, s.deployment(), kind, search)
	if err != nil {
		return out, err
	}
	var all []HarborEntry
	for rows.Next() {
		var e HarborEntry
		var at time.Time
		if err = rows.Scan(&e, &at); err != nil {
			rows.Close()
			return out, err
		}
		e.RefreshedAt = &at
		all = append(all, e)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return out, err
	}
	c, err := s.CatalogV2(ctx)
	if err != nil {
		return out, err
	}
	for _, d := range c.Datasets {
		if kind != "agent" && strings.Contains(strings.ToLower("registered "+d.Name+" "+d.Revision), strings.ToLower(search)) {
			all = append(all, HarborEntry{Kind: "benchmark", Source: "registered", Name: d.Name, ID: d.ID, Version: d.Revision, State: "registered", Members: len(d.CaseIDs)})
		}
	}
	for _, p := range c.Profiles {
		if kind != "benchmark" && strings.Contains(strings.ToLower("registered "+p.AgentKind+" "+p.Name+" "+p.Versions.Agent), strings.ToLower(search)) {
			unattended := p.SourceKind == "fake" || !slices.ContainsFunc(p.DisabledReasons, func(i CheckIssue) bool {
				return i.Code == "evaluation_mode_required" || i.Code == "unattended_unverified"
			})
			all = append(all, HarborEntry{Kind: "agent", Source: "registered", Name: p.AgentKind, Description: p.Name, ID: p.ID, Version: p.Versions.Agent, State: p.ReadinessState, Prepared: p.PreparationState, Connectivity: p.Connectivity, ResourceState: p.ResourceState, Unattended: unattended})
		}
	}
	sort.SliceStable(all, func(i, j int) bool {
		a, b := all[i], all[j]
		return a.Kind+a.Name+a.Source+a.Version < b.Kind+b.Name+b.Source+b.Version
	})
	out.Total = len(all)
	if offset < len(all) {
		out.Items = all[offset:min(offset+limit, len(all))]
	}
	return out, nil
}

func (s *Service) resolveHarbor(ctx context.Context, sel HarborSelection) (harborMetadata, error) {
	var meta harborMetadata
	if sel.ResolvedRevision != "" && sel.Source != "registered" {
		err := s.Pool.QueryRow(ctx, `SELECT metadata FROM harbor_metadata_versions WHERE deployment=$1 AND source=$2 AND name=$3 AND version=$4 AND revision=$5`, s.deployment(), sel.Source, sel.Name, sel.Version, sel.ResolvedRevision).Scan(&meta)
		return meta, translate(err)
	}
	if sel.Source == "registered" {
		d, err := store.New(s.Pool).DatasetV2(ctx, sel.Name)
		if err != nil {
			return meta, translate(err)
		}
		if sel.Version != d.Manifest.Revision {
			return meta, problem(409, "plan_changed", "题集版本已变化")
		}
		meta.Revision = d.ManifestSHA256
		if sel.ResolvedRevision != "" && sel.ResolvedRevision != meta.Revision {
			return meta, problem(409, "plan_changed", "登记版本已变动")
		}
		meta.Tasks = map[string]json.RawMessage{}
		for _, c := range d.Manifest.Tasks {
			meta.Tasks[c.ID], _ = json.Marshal(map[string]any{"installed": map[string]string{"task_path": c.TaskPath, "baseline_sha256": c.BaselineSHA256, "source_sha256": d.SourceSHA256, "environment_image": c.EnvironmentImage}})
		}
		return meta, nil
	}
	in := map[string]any{"action": "resolve", "source": sel.Source, "name": sel.Name, "version": sel.Version}
	err := s.HarborBridge(ctx, in, &meta)
	if err != nil {
		var cached harborMetadata
		if read := s.Pool.QueryRow(ctx, `SELECT metadata FROM harbor_resolutions WHERE deployment=$1 AND source=$2 AND name=$3 AND version=$4`, s.deployment(), sel.Source, sel.Name, sel.Version).Scan(&cached); read == nil {
			return cached, nil
		}
		return meta, err
	}
	if len(meta.Tasks) == 0 {
		return meta, problem(422, "dataset_empty", "Harbor 返回了空题集")
	}
	if _, err = s.Pool.Exec(ctx, `INSERT INTO harbor_metadata_versions(deployment,source,name,version,revision,metadata) VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT DO NOTHING`, s.deployment(), sel.Source, sel.Name, sel.Version, meta.Revision, meta); err != nil {
		return meta, err
	}
	_, err = s.Pool.Exec(ctx, `INSERT INTO harbor_resolutions(deployment,source,name,version,metadata) VALUES($1,$2,$3,$4,$5) ON CONFLICT(deployment,source,name,version) DO UPDATE SET metadata=excluded.metadata,resolved_at=now()`, s.deployment(), sel.Source, sel.Name, sel.Version, meta)
	if err == nil && sel.Source == "hub" {
		e := HarborEntry{Kind: "benchmark", Source: "hub", Name: sel.Name, Version: sel.Version, Members: len(meta.Tasks), State: "recognized"}
		_, err = s.Pool.Exec(ctx, `INSERT INTO harbor_catalog_entries(deployment,source,kind,name,version,entry) VALUES($1,'hub','benchmark',$2,$3,$4) ON CONFLICT(deployment,source,kind,name,version) DO UPDATE SET entry=excluded.entry,refreshed_at=now()`, s.deployment(), e.Name, e.Version, e)
	}
	return meta, err
}

type HarborDatasetRef struct {
	Source  string `json:"source" minLength:"1" maxLength:"128"`
	Name    string `json:"name" minLength:"1" maxLength:"256"`
	Version string `json:"version" minLength:"1" maxLength:"128"`
}
type HarborMembers struct {
	CaseIDs  []string `json:"case_ids"`
	Revision string   `json:"revision"`
}

func (s *Service) HarborMembers(ctx context.Context, d HarborDatasetRef) (HarborMembers, error) {
	var out HarborMembers
	if !domain.CatalogName.MatchString(d.Source) {
		return out, problem(422, "invalid_selection", "无效的目录来源")
	}
	m, err := s.resolveHarbor(ctx, HarborSelection{Source: d.Source, Name: d.Name, Version: d.Version})
	if err != nil {
		return out, err
	}
	out.Revision = m.Revision
	out.CaseIDs = []string{}
	for id := range m.Tasks {
		out.CaseIDs = append(out.CaseIDs, id)
	}
	slices.Sort(out.CaseIDs)
	return out, nil
}

func (s *Service) PreviewHarbor(ctx context.Context, sel HarborSelection) (HarborPreview, error) {
	if s.HarborBridge == nil || s.HarborImage == "" {
		return HarborPreview{}, problem(503, "harbor_worker_unconfigured", "请配置目录 worker 的固定镜像")
	}
	if !domain.CatalogName.MatchString(sel.Source) || len(sel.Name) > 256 || len(sel.Version) > 128 || len(sel.CaseIDs) > 50 || len(sel.Profiles) < 1 || len(sel.Profiles) > 2 {
		return HarborPreview{}, problem(422, "invalid_selection", "无效的 Harbor 选择")
	}
	for _, c := range sel.CaseIDs {
		if !domain.CatalogName.MatchString(c) {
			return HarborPreview{}, problem(422, "invalid_selection", "invalid case id")
		}
	}
	sel.CaseIDs = slices.Clone(sel.CaseIDs)
	slices.Sort(sel.CaseIDs)
	if len(slices.Compact(slices.Clone(sel.CaseIDs))) != len(sel.CaseIDs) {
		return HarborPreview{}, problem(422, "invalid_selection", "duplicate case")
	}
	st := store.New(s.Pool)
	var selected []harborAgent
	seen := map[string]bool{}
	for _, id := range sel.Profiles {
		if !domain.ValidID(id) || seen[id] {
			return HarborPreview{}, problem(422, "invalid_selection", "invalid profile selection")
		}
		seen[id] = true
		p, err := st.ProfileV2(ctx, id)
		if err != nil {
			return HarborPreview{}, translate(err)
		}
		if b := p.Config.HarborAgent; b != nil {
			var fingerprint string
			err = s.Pool.QueryRow(ctx, `SELECT entry->>'adapter_sha256' FROM harbor_catalog_entries WHERE deployment=$1 AND source='harbor' AND kind='agent' AND name=$2 AND version=$3`, s.deployment(), b.Name, p.Config.Versions.Harbor).Scan(&fingerprint)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return HarborPreview{}, err
			}
			if fingerprint != b.AdapterSHA256 {
				return HarborPreview{}, problem(422, "native_adapter_unverified", "当前部署的 Harbor 工厂未确认该适配器及版本")
			}
		}
		candidateSHA := ""
		if b := p.Config.CandidateCLI; b != nil {
			ok, e := st.PublishedCandidate(ctx, s.deployment(), p.ID, p.ConfigSHA256)
			if e != nil {
				return HarborPreview{}, e
			}
			if !ok {
				return HarborPreview{}, problem(422, "candidate_unpublished", "当前部署还没有发布该候选。")
			}
			candidateSHA = b.SHA
		}
		selected = append(selected, harborAgent{id, p.Config.AgentKind, p.Config.Versions.Agent, p.Config.Versions.Harbor, p.Enabled && (p.SourceKind == "fake" || domain.EvaluationModeConfigured(p.Config)), p.Config.HarborAgent, candidateSHA})
	}
	meta, err := s.resolveHarbor(ctx, sel)
	if err != nil {
		return HarborPreview{}, err
	}
	var plan harborPlan
	err = s.HarborBridge(ctx, map[string]any{"action": "preview", "selection": sel, "resolved": meta, "agents": selected, "tools_image": s.HarborToolsImage}, &plan)
	if err != nil {
		return HarborPreview{}, err
	}
	plan.ExecutorImage = s.HarborImage
	if len(plan.Selection.CaseIDs) == 0 || len(plan.Items) == 0 || len(plan.Tasks) != len(plan.Selection.CaseIDs) {
		return HarborPreview{}, fmt.Errorf("incomplete worker preview")
	}
	v := plan.public()
	_, err = s.Pool.Exec(ctx, `INSERT INTO harbor_plans(deployment,sha256,plan) VALUES($1,$2,$3) ON CONFLICT DO NOTHING`, s.deployment(), v.PlanSHA, plan)
	return v, err
}
