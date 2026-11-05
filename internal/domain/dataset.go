package domain

import (
	"encoding/json"
	"fmt"
	"path"
	"strings"
)

type Case struct {
	ID                    string            `json:"id"`
	Fixture               string            `json:"fixture"`
	FixtureSHA256         string            `json:"fixture_sha256"`
	Goal                  string            `json:"goal"`
	TaskType              string            `json:"task_type"`
	Difficulty            string            `json:"difficulty"`
	TestCommand           []string          `json:"test_command"`
	ExpectedChangedFiles  []string          `json:"expected_changed_files"`
	ForbiddenChangedFiles []string          `json:"forbidden_changed_files"`
	AllowedExtraFiles     []string          `json:"allowed_extra_files,omitempty"`
	HiddenTests           []json.RawMessage `json:"hidden_tests,omitempty"`
	MaxSteps              int               `json:"max_steps"`
	MaxCostUSD            json.Number       `json:"max_cost_usd"`
}

type Manifest struct {
	SchemaVersion string `json:"schema_version"`
	SuiteID       string `json:"suite_id"`
	Revision      string `json:"revision"`
	Tasks         []Case `json:"tasks"`
}

func (m Manifest) Validate() error {
	if m.SchemaVersion != "1.0" || m.SuiteID == "" || m.Revision == "" || len(m.Tasks) == 0 {
		return fmt.Errorf("invalid dataset manifest")
	}
	seen := map[string]bool{}
	for _, c := range m.Tasks {
		if c.ID == "" || seen[c.ID] || len(c.HiddenTests) != 0 {
			return fmt.Errorf("duplicate/invalid case or unsupported hidden tests: %s", c.ID)
		}
		seen[c.ID] = true
		if !safePath(c.Fixture) || len(c.FixtureSHA256) != 64 || c.Goal == "" || len(c.ExpectedChangedFiles) == 0 {
			return fmt.Errorf("invalid case definition: %s", c.ID)
		}
		if strings.Join(c.TestCommand, "\x00") != "python\x00-m\x00pytest\x00-q" {
			return fmt.Errorf("unregistered test command: %s", c.ID)
		}
		for _, names := range [][]string{c.ExpectedChangedFiles, c.ForbiddenChangedFiles, c.AllowedExtraFiles} {
			for _, name := range names {
				if !safePath(name) {
					return fmt.Errorf("invalid file constraint: %s", c.ID)
				}
			}
		}
	}
	return nil
}
func safePath(p string) bool {
	return p != "" && p != "." && !path.IsAbs(p) && !strings.ContainsAny(p, "\\:\x00") && path.Clean(p) == p && p != ".." && !strings.HasPrefix(p, "../")
}

type Dataset struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Version        string   `json:"version"`
	ManifestSHA256 string   `json:"manifest_sha256"`
	SourceSHA256   string   `json:"source_sha256"`
	Manifest       Manifest `json:"manifest"`
}

func (d Dataset) Case(id string) (Case, error) {
	for _, c := range d.Manifest.Tasks {
		if c.ID == id {
			return c, nil
		}
	}
	return Case{}, fmt.Errorf("case not found: %s", id)
}
