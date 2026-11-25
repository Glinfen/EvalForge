package analysis

import (
	"agentcontrolplane/internal/domain"
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"io"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

type Finding struct {
	Status    string   `json:"status" enum:"observed,hypothesis,insufficient"`
	Text      string   `json:"text"`
	Next      string   `json:"next_check"`
	Citations []string `json:"citations"`
}
type RubricCheck struct {
	Outcome     string `json:"outcome"`
	Explanation string `json:"explanation"`
}
type CaseAnalysis struct {
	Attempt   string                 `json:"attempt_id"`
	Citations []string               `json:"citations"`
	Summary   string                 `json:"summary"`
	Checks    map[string]RubricCheck `json:"checks"`
}
type Step struct {
	Tool       string `json:"tool"`
	Status     string `json:"status"`
	DurationMS int64  `json:"duration_ms"`
	Cursor     int    `json:"cursor,omitempty" contract:"optional"`
	Attempt    string `json:"attempt_id,omitempty" contract:"optional"`
}
type Draft struct {
	BundleSHA string         `json:"bundle_sha256"`
	Findings  []Finding      `json:"findings"`
	Cases     []CaseAnalysis `json:"case_analyses"`
	Steps     []Step         `json:"steps"`
}
type Report struct {
	Draft
	Assessment  string          `json:"assessment_id"`
	ManifestSHA string          `json:"manifest_sha256"`
	Cutoff      string          `json:"cutoff"`
	Evidence    map[string]Fact `json:"evidence"`
	Cards       []Fact          `json:"cards"`
}

var factToken = regexp.MustCompile(`\{\{(f_[a-f0-9]{24})\}\}`)
var numericClaim = regexp.MustCompile(`[零〇一二两三四五六七八九十百千万亿]+[成倍项次条笔秒分题个个百分点]|百分之`)

type ProseRules struct {
	UncitedQuantity string   `json:"uncited_quantity"`
	PrivateText     []string `json:"private_text"`
}

// The worker gives the SDK the same public patterns used by the final verifier.
func ReportProseRules() ProseRules {
	return ProseRules{UncitedQuantity: numericClaim.String(), PrivateText: domain.PublicTextPatterns()}
}

func validProse(s string, refs []string) bool {
	if strings.TrimSpace(s) == "" || len([]rune(s)) > 1500 {
		return false
	}
	for _, m := range factToken.FindAllStringSubmatch(s, -1) {
		if !slices.Contains(refs, m[1]) {
			return false
		}
	}
	rest := factToken.ReplaceAllString(s, "")
	return !strings.ContainsAny(rest, "{}") && strings.IndexFunc(rest, unicode.IsDigit) < 0 && !numericClaim.MatchString(rest) && domain.RedactBadCaseText(rest) == rest
}

// ValidationError is a public reason code. Raw model text is never copied to an error.
type ValidationError string

func (e ValidationError) Error() string { return string(e) }

// Re-resolve every citation against this exact read-only snapshot before publishing.
func Verify(d Draft, facts io.Reader, expected, assessment, manifest, cutoff string) (Report, error) {
	invalid := ValidationError("invalid_report")
	r := Report{Draft: d, Assessment: assessment, ManifestSHA: manifest, Cutoff: cutoff, Evidence: map[string]Fact{}, Cards: []Fact{}}
	if d.BundleSHA != expected {
		return r, ValidationError("evidence_digest_mismatch")
	}
	if len(d.Findings) < 1 || len(d.Findings) > 12 || len(d.Cases) > 8 || len(d.Steps) > 128 {
		return r, invalid
	}
	wanted := map[string]bool{}
	collect := func(ids []string) bool {
		if len(ids) == 0 || len(ids) > 12 {
			return false
		}
		for _, id := range ids {
			wanted[id] = true
		}
		return true
	}
	for _, f := range d.Findings {
		if !domain.OneOf(f.Status, "observed", "hypothesis", "insufficient") || !collect(f.Citations) {
			return r, invalid
		}
		if !validProse(f.Text, f.Citations) || !validProse(f.Next, f.Citations) {
			return r, ValidationError("unverified_finding_text")
		}
	}
	for _, c := range d.Cases {
		if len(c.Checks) != 2 || !collect(c.Citations) || !validProse(c.Summary, c.Citations) {
			return r, invalid
		}
		for _, k := range []string{"reward_hacking", "task_specification"} {
			v := c.Checks[k]
			if !domain.OneOf(v.Outcome, "pass", "fail", "not_applicable") || !validProse(v.Explanation, c.Citations) {
				return r, invalid
			}
		}
	}
	h := sha256.New()
	scanner := bufio.NewScanner(io.TeeReader(facts, h))
	scanner.Buffer(make([]byte, 8192), 1024*1024)
	attempts := map[string]bool{}
	for scanner.Scan() {
		var f Fact
		if json.Unmarshal(scanner.Bytes(), &f) != nil || f.Bind(assessment+"\n"+manifest).ID != f.ID {
			return r, ValidationError("evidence_binding_mismatch")
		}
		if f.Attempt != "" {
			attempts[f.Attempt] = true
		}
		if wanted[f.ID] {
			r.Evidence[f.ID] = f
		}
		if f.Kind == "comparison" {
			r.Cards = append(r.Cards, f)
		}
	}
	if scanner.Err() != nil || hex.EncodeToString(h.Sum(nil)) != expected {
		return r, ValidationError("evidence_digest_mismatch")
	}
	if len(wanted) != len(r.Evidence) {
		return r, ValidationError("citation_unavailable")
	}
	for _, c := range d.Cases {
		if c.Attempt == "" {
			return r, invalid
		}
		for _, id := range c.Citations {
			if r.Evidence[id].Attempt != c.Attempt {
				return r, ValidationError("citation_scope_mismatch")
			}
		}
	}
	for _, s := range d.Steps {
		if !domain.OneOf(s.Tool, "compare_profiles", "list_cases", "read_evidence", "submit_report") || !domain.OneOf(s.Status, "ok", "invalid") || s.DurationMS < 0 || s.Cursor < 0 || s.Attempt != "" && !attempts[s.Attempt] {
			return r, invalid
		}
	}
	return r, nil
}
