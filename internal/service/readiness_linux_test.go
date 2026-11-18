//go:build linux

package service

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

type inspectRecorder struct {
	calls     [][]string
	inventory string
}

func (r *inspectRecorder) Run(_ context.Context, _ []string, args ...string) ([]byte, error) {
	r.calls = append(r.calls, args)
	return []byte(r.inventory), nil
}

func TestReadinessInspectsCorpusInOneBatch(t *testing.T) {
	cli := &inspectRecorder{}
	probe := WorkerReadinessProbe{CLI: cli, DataRoot: t.TempDir(), MinFreeDiskBytes: 1}
	var images []string
	for i := range 31 { // 30 task images plus the executor
		images = append(images, fmt.Sprintf("sha256:%064x", i))
	}
	state, codes := probe.CheckResources(t.Context(), images)
	expected := append([]string{"image", "inspect", "--format", "{{.Id}}", "--"}, images...)
	if state != "ready" || len(codes) != 0 || len(cli.calls) != 1 || !slices.Equal(cli.calls[0], expected) {
		t.Fatal(state, codes, cli.calls)
	}
	cli.calls = nil
	cli.inventory = strings.Join(images, "\n")
	scan := probe.forScan(t.Context())
	for range 2 {
		if state, codes = scan.CheckResources(t.Context(), images); state != "ready" {
			t.Fatal(state, codes)
		}
	}
	if len(cli.calls) != 1 || !slices.Equal(cli.calls[0], []string{"image", "ls", "--all", "--no-trunc", "--quiet"}) {
		t.Fatal("expected a single local image listing across profiles", cli.calls)
	}
}

// The server verification image supplies Docker CLI; only image inspect runs.
func TestReadinessLinuxResources(t *testing.T) {
	image := os.Getenv("ACP_READINESS_TEST_IMAGE")
	if image == "" {
		t.Skip("ACP_READINESS_TEST_IMAGE requires isolated server verification")
	}
	root := t.TempDir()
	p := WorkerReadinessProbe{DataRoot: root, MinFreeDiskBytes: 1}
	for _, tt := range []struct {
		name        string
		images      []string
		minimum     uint64
		state, code string
	}{
		{"existing fixed image", []string{image}, 1, "ready", ""},
		{"missing image", []string{"sha256:" + strings.Repeat("0", 64)}, 1, "not_ready", "image_unavailable"},
		{"one missing in batch", []string{image, "sha256:" + strings.Repeat("0", 64)}, 1, "not_ready", "image_unavailable"},
		{"disk threshold", []string{image}, ^uint64(0), "not_ready", "disk_low"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p.MinFreeDiskBytes = tt.minimum
			state, codes := p.CheckResources(context.Background(), tt.images)
			if state != tt.state || (tt.code != "" && (len(codes) != 1 || codes[0] != tt.code)) {
				t.Fatal(state, codes)
			}
		})
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 0 {
		t.Fatal("probe leaked temporary files", entries, err)
	}
}
