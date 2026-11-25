package service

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
	"regexp"
	"strings"
	"time"

	"agentcontrolplane/internal/analysis"
	"agentcontrolplane/internal/artifacts"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/evaluation"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/store"
	"agentcontrolplane/internal/trace"
	"github.com/jackc/pgx/v5"
)

type analysisJob struct {
	Mode                                                                                   string
	ID, Assessment, Manifest, Question, Input, Image, State, Reason, Bundle, Model, Effort string
	Samples                                                                                []string
	Limit                                                                                  int
	Created, StartIntent                                                                   bool
	Exit                                                                                   *int
	Deadline                                                                               *time.Time
	Cutoff                                                                                 time.Time
}

func (s *Service) analysisDir(root, id string) string {
	return filepath.Join(root, s.deployment(), "assistant", id)
}

type modelInput struct {
	Schema     string               `json:"schema"`
	Assessment string               `json:"assessment_id"`
	Manifest   string               `json:"manifest_sha256"`
	Rules      string               `json:"rules_version"`
	Cutoff     string               `json:"cutoff"`
	Bundle     string               `json:"bundle_sha256"`
	Question   string               `json:"question"`
	Model      string               `json:"model"`
	Effort     string               `json:"effort"`
	Limit      int                  `json:"request_limit"`
	ProseRules *analysis.ProseRules `json:"prose_rules,omitempty"`
}

func (s *Service) prepareAnalysis(ctx context.Context, tx pgx.Tx, j analysisJob) (string, error) {
	r, err := store.New(tx).Assessment(ctx, j.Assessment)
	if err != nil {
		return "", err
	}
	if r.ManifestSHA256 != j.Manifest {
		return "", errors.New("assessment_hash_mismatch")
	}
	selected, err := analysis.Select(r, j.Samples)
	if err != nil {
		return "", err
	}
	root := s.analysisDir(s.DataRoot, j.ID)
	if err = os.MkdirAll(filepath.Join(root, "output"), 0700); err != nil {
		return "", err
	}
	temp, err := os.MkdirTemp(root, ".evidence-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(temp)
	dst, err := os.OpenFile(filepath.Join(temp, "facts.jsonl"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	defer dst.Close()
	h := sha256.New()
	writer := bufio.NewWriter(io.MultiWriter(dst, h))
	enc := json.NewEncoder(writer)
	emit := func(f analysis.Fact) error { return enc.Encode(f.Bind(j.Assessment + "\n" + j.Manifest)) }
	for _, f := range analysis.SummaryFacts(selected) {
		if err = emit(f); err != nil {
			return "", err
		}
	}
	for _, item := range selected.Manifest.Items {
		if err = analysis.ItemFacts(item, selected.Outcomes[item.SampleID], emit); err != nil {
			return "", err
		}
		if item.AttemptID != "" {
			if err = s.analysisAttemptFacts(ctx, tx, item, r.Manifest.Cutoff, emit); err != nil {
				return "", err
			}
		}
	}
	if err = writer.Flush(); err != nil {
		return "", err
	}
	if err = dst.Sync(); err != nil {
		return "", err
	}
	if err = dst.Close(); err != nil {
		return "", err
	}
	digest := hex.EncodeToString(h.Sum(nil))
	rules := analysis.ReportProseRules()
	config := modelInput{Schema: "acp.analysis/1", Assessment: j.Assessment, Manifest: j.Manifest, Rules: r.Manifest.RulesVersion, Cutoff: j.Cutoff.UTC().Format(time.RFC3339Nano), Bundle: digest, Question: j.Question, Model: j.Model, Effort: j.Effort, Limit: j.Limit, ProseRules: &rules}
	b, _ := json.Marshal(config)
	if err = os.WriteFile(filepath.Join(temp, "config.json"), b, 0600); err != nil {
		return "", err
	}
	input := filepath.Join(root, "input")
	if err = os.Rename(temp, input); err != nil {
		// A worker may have published the directory just before its DB transaction rolled back.
		existing, readErr := os.Open(filepath.Join(input, "facts.jsonl"))
		if readErr != nil {
			return "", err
		}
		defer existing.Close()
		old := sha256.New()
		if _, err = io.Copy(old, existing); err != nil {
			return "", err
		}
		cfg, readErr := os.ReadFile(filepath.Join(input, "config.json"))
		// An earlier worker may have sealed this exact input before prose rules were included.
		config.ProseRules = nil
		legacy, _ := json.Marshal(config)
		if readErr != nil || (string(cfg) != string(b) && string(cfg) != string(legacy)) || hex.EncodeToString(old.Sum(nil)) != digest {
			return "", errors.New("evidence_snapshot_conflict")
		}
	}
	return digest, nil
}

var publicType = regexp.MustCompile(`^[[:alnum:]_.-]{1,100}$`)

// Classify known lifecycle markers without disclosing untrusted exception messages.
func lifecycleEvidence(e *runner.ProtocolErrorV2) string {
	fields := []string{e.Stage, e.Category}
	if publicType.MatchString(e.NativeType) {
		fields = append(fields, e.NativeType)
	}
	msg := strings.ToLower(e.Message)
	switch {
	case strings.Contains(msg, "native command cleanup was not confirmed"):
		fields = append(fields, "native command cleanup was not confirmed")
	case strings.Contains(msg, "create") && (strings.Contains(msg, "timed out") || strings.Contains(msg, "timeout") || strings.Contains(msg, "unknown")):
		fields = append(fields, "container create did not complete")
	}
	return strings.Join(fields, " · ")
}

// This projection uses the same Harbor verifier record that was imported by the grader.
func verifierEvidence(data []byte) string {
	var v evaluation.VerifierRecord
	if json.Unmarshal(data, &v) != nil {
		return "verifier record unreadable"
	}
	if v.Schema == "acp.verifier/3" && v.Contract == domain.HarborRewards && v.State == "failed" && v.Rewards == nil && v.ErrorCategory != nil && *v.ErrorCategory == "resource_error" && domain.OneOf(v.ErrorStage, "preparing", "cleanup") {
		parts := []string{"verifier did not start", v.ErrorStage}
		for _, name := range []string{v.NativeType, v.PrimaryError} {
			if publicType.MatchString(name) {
				parts = append(parts, name)
			}
		}
		return strings.Join(parts, " · ")
	}
	if v.State == "succeeded" && v.Rewards != nil {
		return "verifier returned rewards"
	}
	return "verifier start and result unconfirmed"
}

func (s *Service) analysisAttemptFacts(ctx context.Context, tx pgx.Tx, i evaluation.AssessmentItem, cut time.Time, emit func(analysis.Fact) error) error {
	base := analysis.Fact{Sample: i.SampleID, Attempt: i.AttemptID, Profile: i.ProfileID}
	put := func(kind, label, value string) error {
		f := base
		f.Kind = kind
		f.Label = label
		f.Value = value
		return emit(f)
	}
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT result_json FROM attempts WHERE id=$1 AND deployment_id=$2 AND finished_at<=$3`, i.AttemptID, s.deployment(), cut).Scan(&raw)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	var res runner.ResultV2
	if len(raw) > 0 && json.Unmarshal(raw, &res) == nil && res.AttemptID == i.AttemptID {
		root, rootErr := trace.OwnerRoot(s.DataRoot, s.deployment(), domain.Owner{Kind: "attempt", ID: i.AttemptID})
		if rootErr != nil {
			return rootErr
		}
		if err = nativeTrialFacts(root, cut, base, emit); err != nil {
			return err
		}
		details := []*runner.ProtocolErrorV2{res.InitialEvaluation.Error, res.Collection.Error}
		if res.AgentExecution != nil {
			details = append(details, res.AgentExecution.Error)
			if err = put("stage", "agent_execution", string(res.AgentExecution.State)); err != nil {
				return err
			}
		}
		for _, e := range details {
			if e != nil {
				if err = put("error", "lifecycle", lifecycleEvidence(e)); err != nil {
					return err
				}
			}
		}
		// Artifacts have no historical publication timestamp. Only expose IDs and
		// hashes bound to a terminal result at or before the assessment cutoff.
		for _, a := range res.ArtifactManifest {
			if !publicType.MatchString(a.Role) || !domain.ValidID(a.ID) || !domain.SHA256Pattern.MatchString(a.SHA256) {
				continue
			}
			known, dep, e := store.New(tx).ArtifactV2(ctx, a.ID)
			if errors.Is(e, pgx.ErrNoRows) {
				continue
			}
			if e != nil {
				return e
			}
			if dep != s.deployment() || known.Owner.Kind != "attempt" || known.Owner.ID != i.AttemptID || known.SHA256 != a.SHA256 {
				continue
			}
			f := base
			f.Kind = "artifact"
			f.Label = a.Role
			f.Artifact = a.ID
			f.SHA = a.SHA256
			f.Value = fmt.Sprintf("%s · %d bytes", a.Role, a.Size)
			if err = emit(f); err != nil {
				return err
			}
			if known.Role == "raw_trace" && known.Size <= 8192 {
				if file, e := artifacts.OpenPublished(root, known); e == nil {
					data, readErr := io.ReadAll(file)
					file.Close()
					if readErr != nil {
						return readErr
					}
					if value := agentExitSignal(data); value != "" {
						signal := f
						signal.Kind = "error"
						signal.Label = "agent_exit"
						signal.Value = value
						if err = emit(signal); err != nil {
							return err
						}
					}
				}
			}
			if known.Role == "verifier_record" && known.Size <= domain.MaxProtocolBytes {
				f.Kind = "stage"
				f.Label = "harbor_verifier"
				f.Value = "verifier record unavailable"
				root, err := trace.OwnerRoot(s.DataRoot, dep, known.Owner)
				if err != nil {
					return err
				}
				if file, e := artifacts.OpenPublished(root, known); e == nil {
					data, e := io.ReadAll(io.LimitReader(file, domain.MaxProtocolBytes+1))
					file.Close()
					if e != nil {
						return e
					}
					f.Value = verifierEvidence(data)
				}
				if err = emit(f); err != nil {
					return err
				}
			}
		}
	} else if err = put("coverage", "lifecycle", "terminal detail unavailable at cutoff"); err != nil {
		return err
	}

	// Historical reconciliation only contributes evidence visible when this report was sealed.
	historical, err := store.New(tx).UsageSummary(ctx, domain.Owner{Kind: "attempt", ID: i.AttemptID}, cut)
	if err != nil {
		return err
	}
	if h := historical.History; h != nil && domain.OneOf(h.Disposition, "agent_not_started", "unrecoverable_original_workspace", "review_harbor_regrade_inputs") {
		f := base
		f.Kind = "coverage"
		f.Label = "historical_verifier"
		f.SHA = h.GradeSHA
		f.Value = h.Disposition + " · verifier did not start"
		if err = emit(f); err != nil {
			return err
		}
	}
	return s.analysisTraceFacts(ctx, tx, i, cut, base, emit)
}
