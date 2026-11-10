package artifacts_test

import (
	"agentcontrolplane/internal/artifacts"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestPublishedDescriptorSurvivesReplacementAndRejectsFIFO(t *testing.T) {
	root, a := publication(t, 3)
	if err := syscall.Mkfifo(filepath.Join(root, "shared/fifo"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := artifacts.Publish(root, "shared/fifo", a); err == nil {
		t.Fatal("FIFO accepted")
	}
	if err := artifacts.Publish(root, "shared/source", a); err != nil {
		t.Fatal(err)
	}
	file, err := artifacts.OpenPublished(root, a)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	path := filepath.Join(root, a.Path)
	if err = os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, []byte("bad"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(file)
	if err != nil || string(got) != "eee" {
		t.Fatal("download reopened replaced path")
	}
}
