package service

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/evaluation"
)

func TestAdapterSourceBoundsAndChangedRevision(t *testing.T) {
	base := t.TempDir()
	folder := filepath.Join(base, "cli")
	if err := os.Mkdir(folder, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(folder, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("main.py", "print(1)")
	write(".env", "private")
	write("auth.py", "access_token = \"synthetic_long_secret_value\"")
	write("archive.bin", "binary")
	privateFile := filepath.Join(base, "outside.py")
	if err := os.WriteFile(privateFile, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(privateFile, filepath.Join(folder, "outside-alias.py")); err != nil {
		t.Fatal(err)
	}
	out, err := snapshotSource(base, "cli")
	if err != nil || len(out.Files) != 1 || len(out.Excluded) != 4 {
		t.Fatal(out.Excluded, err)
	}
	h := domain.TreeSHA(out.Files)
	write("main.py", "print(2)")
	next, err := snapshotSource(base, "cli")
	if err != nil || domain.TreeSHA(next.Files) == h || out.Files["main.py"] != "print(1)" {
		t.Fatal("changed source not independently frozen", err)
	}
	for _, p := range []string{".", "..", "../cli", "cli/../cli", ".config", filepath.ToSlash(base)} {
		if _, err = snapshotSource(base, p); err == nil {
			t.Fatal("outside or hidden location accepted", p)
		}
	}
	if os.Symlink(folder, filepath.Join(base, "linked")) == nil {
		if _, err = snapshotSource(base, "linked"); err == nil {
			t.Fatal("followed source root link")
		}
	}
	raw, err := os.ReadFile("../../testdata/v05/cli/adapter.json")
	if err != nil {
		t.Fatal(err)
	}
	b := domain.CandidateBinding{SourceSHA: h, Files: map[string]string{"adapter.json": string(raw), "source/cli.py": "print(1)"}}
	b.SHA = domain.TreeSHA(b.Files)
	if _, err = b.Manifest(); err != nil {
		t.Fatal(err)
	}
	b.Files["adapter.json"] = strings.Replace(string(raw), "--yes", "", 1)
	if _, err = b.Manifest(); err == nil {
		t.Fatal("mutated bytes passed")
	}
	b.SHA = domain.TreeSHA(b.Files)
	if _, err = b.Manifest(); err == nil {
		t.Fatal("missing unattended option passed")
	}
}

func TestAdapterFrozenInputRecovery(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "cli")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "main.py")
	if err := os.WriteFile(file, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	job := t.TempDir()
	cfg := adapterConfig{Schema: "acp.adapt/1", InputSHA: strings.Repeat("a", 64)}
	original, err := freezeAdapterInput(job, base, "cli", cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(file, []byte("updated upstream"), 0600); err != nil {
		t.Fatal(err)
	}
	recovered, err := freezeAdapterInput(job, base, "cli", cfg)
	if err != nil || recovered != original {
		t.Fatal("retry changed its input", err)
	}
	cfg.InputSHA = strings.Repeat("b", 64)
	if _, err = freezeAdapterInput(job, base, "cli", cfg); !errors.Is(err, errAdapterSnapshot) {
		t.Fatal("different job inherited old snapshot", err)
	}
	newRevision, err := freezeAdapterInput(t.TempDir(), base, "cli", cfg)
	if err != nil || newRevision == original {
		t.Fatal("new revision did not capture upstream change", err)
	}
	if err = os.WriteFile(filepath.Join(job, "input", "source.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg.InputSHA = strings.Repeat("a", 64)
	if _, err = freezeAdapterInput(job, base, "cli", cfg); !errors.Is(err, errAdapterSnapshot) {
		t.Fatal("corrupted snapshot accepted on recovery", err)
	}
}

func TestAdapterRevisionComparison(t *testing.T) {
	first := domain.SnapshotV2{Config: domain.ProfileConfigV2{AgentKind: "fixture-cli", CandidateCLI: &domain.CandidateBinding{SHA: strings.Repeat("a", 64)}}}
	second := first
	second.Config.CandidateCLI = &domain.CandidateBinding{SHA: strings.Repeat("b", 64)}
	protocol := evaluation.Protocol{}
	a, b := assessmentConditions(first, protocol), assessmentConditions(second, protocol)
	if a["agent"] == b["agent"] || a["model"] != b["model"] {
		t.Fatal("changed CLI package was lost as a comparison variable")
	}
}
