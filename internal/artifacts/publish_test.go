package artifacts_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"agentcontrolplane/internal/artifacts"
	"agentcontrolplane/internal/domain"
	"github.com/google/uuid"
)

func publication(t *testing.T, size int64) (string, domain.ArtifactV2) {
	t.Helper()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "shared"), 0750); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(root, "shared", "source"))
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	buf := bytes.Repeat([]byte("e"), 64*1024)
	for remaining := size; remaining > 0; {
		n := int64(len(buf))
		if n > remaining {
			n = remaining
		}
		if _, err = io.MultiWriter(f, h).Write(buf[:n]); err != nil {
			t.Fatal(err)
		}
		remaining -= n
	}
	f.Close()
	id := uuid.NewString()
	return root, domain.ArtifactV2{ID: id, Owner: domain.Owner{Kind: "attempt", ID: uuid.NewString()}, Role: "raw_trace", Path: "published/" + id, Size: size, SHA256: hex.EncodeToString(h.Sum(nil)), State: "published", RedactionVersion: "test"}
}
func TestPublishRetryAndVerifiedStreaming(t *testing.T) {
	root, a := publication(t, 32*1024*1024)
	if err := artifacts.Publish(root, "shared/source", a); err != nil {
		t.Fatal(err)
	}
	if err := artifacts.Publish(root, "shared/source", a); err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f, err := artifacts.OpenPublished(root, a)
	if err != nil {
		t.Fatal(err)
	}
	n, err := io.Copy(io.Discard, f)
	f.Close()
	runtime.ReadMemStats(&after)
	if err != nil || n != a.Size {
		t.Fatalf("stream %d: %v", n, err)
	}
	if after.TotalAlloc-before.TotalAlloc > 2*1024*1024 {
		t.Fatal("download allocated memory proportional to artifact size")
	}
	if err = os.Chmod(filepath.Join(root, a.Path), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, a.Path), []byte("bad"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = artifacts.OpenPublished(root, a); err == nil {
		t.Fatal("corruption accepted before response")
	}
}
func TestPublishRejectsUnsafeAndMissingEvidence(t *testing.T) {
	root, a := publication(t, 3)
	for _, path := range []string{"../outside", "shared/../source", "/source", "shared", "missing", "shared\\source"} {
		if err := artifacts.Publish(root, path, a); err == nil {
			t.Fatalf("accepted %s", path)
		}
	}
	bad := a
	bad.SHA256 = domain.SHA256([]byte("wrong"))
	if err := artifacts.Publish(root, "shared/source", bad); err == nil {
		t.Fatal("wrong hash accepted")
	}
	bad = a
	bad.Size = domain.MaxArtifactBytes + 1
	if err := artifacts.Publish(root, "shared/source", bad); err == nil {
		t.Fatal("quota accepted")
	}
	if err := os.Symlink(filepath.Join(root, "shared/source"), filepath.Join(root, "shared/link")); err == nil {
		if err = artifacts.Publish(root, "shared/link", a); err == nil {
			t.Fatal("symlink accepted")
		}
	}
}
