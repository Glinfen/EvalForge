package evaluation_test

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/evaluation"
)

func replayArchive(t *testing.T, schema, kind, status string, directories []string, withFile bool) (*os.File, int64) {
	t.Helper()
	destination := "artifacts/tmp/workspace"
	if kind == "file" {
		destination += "/answer.txt"
	}
	manifest, err := json.Marshal([]any{map[string]any{
		"source": "/tmp/workspace", "destination": destination, "type": kind, "status": status,
	}})
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		"result.json":             []byte(`{"id":"00000000-0000-4000-8000-000000000001","task_name":"original","trial_name":"source","trial_uri":"file:///fixture/trial","task_checksum":"` + strings.Repeat("a", 64) + `","task_id":{"path":"/fixture/task"},"config":{"task":{"path":"/fixture/task"}},"agent_info":{"name":"fixture","version":"1"}}`),
		"artifacts/manifest.json": manifest,
	}
	if withFile {
		files["artifacts/tmp/workspace/answer.txt"] = []byte("lifecycle-ok\n")
	}
	listing := []any{}
	for name, content := range files {
		listing = append(listing, map[string]any{"path": name, "size": len(content), "sha256": domain.SHA256(content)})
	}
	header := map[string]any{"schema": schema, "identity_sha256": strings.Repeat("b", 64), "files": listing}
	if schema == "acp.replay/2" {
		header["directories"] = directories
	}
	files["acp-replay.json"], err = json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(t.TempDir(), "replay.zip"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	w := zip.NewWriter(f)
	for name, content := range files {
		entry, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = entry.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	return f, info.Size()
}

func TestCheckReplayDirectoryInventory(t *testing.T) {
	parents := []string{"artifacts/tmp", "artifacts/tmp/workspace"}
	tree := append(append([]string{}, parents...), "artifacts/tmp/workspace/output", "artifacts/tmp/workspace/output/ready")
	quota := append([]string{}, tree...)
	for i := 0; i < 20000; i++ {
		quota = append(quota, fmt.Sprintf("artifacts/d%d", i))
	}
	for _, tc := range []struct {
		name        string
		directories []string
		status      string
		withFile    bool
		valid       bool
	}{
		{"mixed", tree, "ok", true, true},
		{"directories-only", tree, "ok", false, true},
		{"empty", parents, "empty", false, true},
		{"parent-missing", tree[1:], "ok", true, false},
		{"duplicate", append(append([]string{}, tree...), tree[0]), "ok", true, false},
		{"unsafe", append(append([]string{}, tree...), "artifacts/../escaped"), "ok", true, false},
		{"file-conflict", append(append([]string{}, tree...), "artifacts/tmp/workspace/answer.txt"), "ok", true, false},
		{"file-parent", append(append([]string{}, tree...), "artifacts/tmp/workspace/answer.txt/child"), "ok", true, false},
		{"quota", quota, "ok", true, false},
		{"null", nil, "ok", true, false},
		{"empty-with-children", tree, "empty", false, false},
		{"declared-directory-missing", []string{"artifacts/tmp"}, "ok", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, size := replayArchive(t, "acp.replay/2", "directory", tc.status, tc.directories, tc.withFile)
			err := evaluation.CheckReplay(f, size, strings.Repeat("b", 64))
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%v, got %v", tc.valid, err)
			}
		})
	}
}

func TestCheckReplayLegacyDirectoryCoverage(t *testing.T) {
	for _, tc := range []struct {
		name, kind, status string
		withFile, valid    bool
	}{
		{"file", "file", "ok", true, true},
		{"directory-unproven", "directory", "ok", true, false},
		{"empty", "directory", "empty", false, true},
		{"empty-with-files", "directory", "empty", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, size := replayArchive(t, "acp.replay/1", tc.kind, tc.status, nil, tc.withFile)
			err := evaluation.CheckReplay(f, size, strings.Repeat("b", 64))
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%v, got %v", tc.valid, err)
			}
		})
	}
}
