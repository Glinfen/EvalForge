package evaluation

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"text/template"
	"time"

	"agentcontrolplane/internal/domain"
)

//go:embed report.tmpl
var reportTemplate string

type ReportLink struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
	URL  string `json:"url"`
}
type ConfigurationDifference struct {
	Field     string          `json:"field"`
	Baseline  json.RawMessage `json:"baseline"`
	Candidate json.RawMessage `json:"candidate"`
}
type FixedReport struct {
	FormatVersion string `json:"schema"`
	AssessmentReport
	DatasetRole    string                          `json:"dataset_role"`
	Configurations map[string]*PublicConfiguration `json:"configurations"`
	Differences    []ConfigurationDifference       `json:"configuration_differences"`
	Evidence       []ReportLink                    `json:"evidence_links"`
	Limitations    []string                        `json:"limitations"`
}

// Derive presentation solely from sealed bytes. Evidence links resolve through
// durable authenticated records, even when an underlying file is unavailable.
func fixedReport(r AssessmentReport) (FixedReport, error) {
	d := FixedReport{FormatVersion: "acp.evaluation-report/1", AssessmentReport: r, DatasetRole: "unrecorded",
		Configurations: map[string]*PublicConfiguration{}, Differences: []ConfigurationDifference{}, Evidence: []ReportLink{}, Limitations: []string{}}
	if r.Provisional || !domain.ValidID(r.ID) || !domain.ValidID(r.Manifest.ExperimentID) || !domain.SHA256Pattern.MatchString(r.ManifestSHA256) {
		return d, fmt.Errorf("sealed assessment required")
	}
	if r.Manifest.RulesVersion == PerformanceVersion {
		d.FormatVersion = "acp.evaluation-report/2"
	}
	seen := map[string]bool{}
	add := func(kind, id, path string) {
		if domain.ValidID(id) && !seen[path] {
			d.Evidence = append(d.Evidence, ReportLink{kind, id, path})
			seen[path] = true
		}
	}
	add("assessment", r.ID, "/api/v2/assessments/"+r.ID)
	add("experiment", r.Manifest.ExperimentID, "/api/v2/experiments/"+r.Manifest.ExperimentID)
	if ds := r.Manifest.Dataset; ds != nil {
		d.DatasetRole = ds.Role
		for _, m := range ds.Members {
			add("bad_case_revision", m.BadCaseRevisionID, "/api/v2/bad-cases/"+m.BadCaseID+"?revision_id="+m.BadCaseRevisionID)
			add("original_attempt", m.OriginalAttemptID, "/api/v2/attempts/"+m.OriginalAttemptID)
		}
	}
	for _, i := range r.Manifest.Items {
		if i.Configuration != nil {
			d.Configurations[i.ProfileID] = i.Configuration
		}
		add("attempt", i.AttemptID, "/api/v2/attempts/"+i.AttemptID)
		for _, m := range i.Metrics {
			add("grade_run", m.GradeID, "/api/v2/grade-runs/"+m.GradeID)
			for _, score := range m.Scores {
				if ref := score.TargetRef; ref != nil && domain.ValidID(ref.TraceRevisionID) && domain.SHA256Pattern.MatchString(score.TargetKey) {
					path := "/api/v2/trace-revisions/" + ref.TraceRevisionID + "/nodes/" + score.TargetKey
					if !seen[path] {
						d.Evidence = append(d.Evidence, ReportLink{"trace_node", score.TargetKey, path})
						seen[path] = true
					}
				}
			}
		}
	}
	if c := r.Comparison; c != nil {
		left, right := d.Configurations[c.BaselineProfileID], d.Configurations[c.CandidateProfileID]
		if left != nil && right != nil {
			a, err := configFields(left)
			if err != nil {
				return d, err
			}
			b, err := configFields(right)
			if err != nil {
				return d, err
			}
			for k, v := range a {
				if !bytes.Equal(v, b[k]) {
					d.Differences = append(d.Differences, ConfigurationDifference{k, v, b[k]})
				}
			}
			sort.Slice(d.Differences, func(i, j int) bool { return d.Differences[i].Field < d.Differences[j].Field })
		}
		if !c.Compatible {
			d.Limitations = append(d.Limitations, "配置存在未控制的差异，仅支持并列查看。")
		}
	}
	if r.Manifest.Partial {
		d.Limitations = append(d.Limitations, "部分报告只覆盖截止时已获得的执行和评分。")
	}
	if r.Manifest.SourceKind == "fake" {
		d.Limitations = append(d.Limitations, "模拟执行结果只验证平台流程。")
	}
	if d.DatasetRole == domain.RegressionRole || d.DatasetRole == "development_source" {
		d.Limitations = append(d.Limitations, "题目用于开发与修复验证，分数只描述该题集上的表现。")
	} else if d.DatasetRole != "independent_evaluation" {
		d.Limitations = append(d.Limitations, "该封存记录未声明独立评测用途。")
	}
	if r.OperationInProgress {
		d.Limitations = append(d.Limitations, "截止时仍有操作进行中，全部操作费用为当时的已知小计。")
	}
	incompleteCosts, missingScores := false, false
	for _, s := range r.Summaries {
		incompleteCosts = incompleteCosts || s.SelectedCost.NComplete < s.SelectedCost.NTotal || s.OperationCost.NComplete < s.OperationCost.NTotal
		missingScores = missingScores || s.V < s.N
	}
	if incompleteCosts {
		d.Limitations = append(d.Limitations, "存在费用覆盖缺口，已知小计只包含已观测费用。")
	}
	if missingScores {
		d.Limitations = append(d.Limitations, "部分计划样本缺少有效判分，有效评分通过率仅覆盖已判分样本。")
	}
	return d, nil
}

func configFields(c *PublicConfiguration) (map[string]json.RawMessage, error) {
	raw, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	err = json.Unmarshal(raw, &fields)
	return fields, err
}

func reportJSON(v any) (string, error) {
	raw, err := json.MarshalIndent(v, "", "  ")
	return "    " + strings.ReplaceAll(string(raw), "\n", "\n    "), err
}
func reportRate(r Rate) string {
	if r.Reason == "not_applicable" {
		return "不适用"
	}
	if r.Value == nil {
		return fmt.Sprintf("%d/%d（%s）", r.Numerator, r.Denominator, r.Reason)
	}
	return fmt.Sprintf("%d/%d（%.1f%%）", r.Numerator, r.Denominator, *r.Value*100)
}

var markdownReport = template.Must(template.New("assessment").Funcs(template.FuncMap{
	"costText": func(c Cost) string {
		if c.Coverage == "complete" {
			return "合计 " + c.KnownUSD + " USD"
		}
		text := "暂无可核实金额"
		if c.KnownUnits > 0 {
			text = "已知小计 " + c.KnownUSD + " USD"
		}
		if c.UnknownUnits == nil {
			return text + "，其余笔数未知"
		}
		return fmt.Sprintf("%s，另有 %d 笔待核实", text, *c.UnknownUnits)
	},
	"jsonBlock": reportJSON, "rate": reportRate, "utc": func(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) },
}).Parse(reportTemplate))

func RenderReport(r AssessmentReport, format string) ([]byte, error) {
	d, err := fixedReport(r)
	if err != nil {
		return nil, err
	}
	switch format {
	case "json":
		raw, err := json.MarshalIndent(d, "", "  ")
		return append(raw, '\n'), err
	case "markdown":
		var out bytes.Buffer
		err = markdownReport.Execute(&out, d)
		if err == nil && d.FormatVersion == "acp.evaluation-report/2" {
			err = performanceTemplate.Execute(&out, d)
		}
		return out.Bytes(), err
	default:
		return nil, fmt.Errorf("unknown report format")
	}
}
