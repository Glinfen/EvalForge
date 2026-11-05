package artifacts

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/runner"
	"github.com/google/uuid"
)

func TestRegisteredArtifactBoundaries(t *testing.T) {
	for _, scenario := range []string{"valid", "unregistered", "traversal", "wrong-hash", "oversize", "directory", "file-symlink", "output-symlink", "attempt-symlink"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			id := uuid.NewString()
			out := filepath.Join(root, id, "output")
			if err := os.MkdirAll(out, 0700); err != nil {
				t.Fatal(err)
			}
			data := []byte("redacted report\n")
			name := "verifier.log"
			file := filepath.Join(out, name)
			if err := os.WriteFile(file, data, 0600); err != nil {
				t.Fatal(err)
			}
			manifest := []runner.Artifact{{Name: name, Size: int64(len(data)), SHA256: domain.SHA256(data), Truncated: true}}
			var want error
			switch scenario {
			case "unregistered":
				manifest = nil
				want = ErrNotFound
			case "traversal":
				name = "../verifier.log"
				want = ErrNotFound
			case "wrong-hash":
				if err := os.WriteFile(file, []byte("different bytes\n"), 0600); err != nil {
					t.Fatal(err)
				}
				want = ErrCorrupt
			case "oversize":
				if err := os.Truncate(file, 1024*1024+1); err != nil {
					t.Fatal(err)
				}
				want = ErrLimit
			case "directory":
				if err := os.Remove(file); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(file, 0700); err != nil {
					t.Fatal(err)
				}
				want = ErrUnsafe
			case "file-symlink", "output-symlink", "attempt-symlink":
				outside := t.TempDir()
				if err := os.WriteFile(filepath.Join(outside, name), data, 0600); err != nil {
					t.Fatal(err)
				}
				link, target := file, filepath.Join(outside, name)
				if scenario == "output-symlink" {
					link, target = out, outside
				}
				if scenario == "attempt-symlink" {
					link, target = filepath.Join(root, id), outside
				}
				// Only rename this test's generated paths, preserving the original for cleanup.
				if err := os.Rename(link, link+"-original"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, link); err != nil {
					t.Skip("symlink creation unavailable on this host")
				}
				want = ErrUnsafe
			}
			got, err := Read(root, id, name, manifest)
			if want != nil {
				if !errors.Is(err, want) {
					t.Fatalf("expected %v, got %v", want, err)
				}
				if len(got.Data) > 0 {
					t.Fatal("rejected bytes escaped")
				}
				return
			}
			if err != nil || string(got.Data) != string(data) || !got.Truncated {
				t.Fatalf("valid artifact: %+v %v", got, err)
			}
		})
	}
}
