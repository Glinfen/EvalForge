//go:build linux

package service

import (
	"context"
	"os"
	"strings"
	"testing"
)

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
