// Package artifacts reads only immutable, registered runner output.
package artifacts

import (
	"errors"
	"io"
	"os"
	"path/filepath"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/runner"
	"github.com/google/uuid"
)

var (
	ErrNotFound = errors.New("artifact not registered or unavailable")
	ErrUnsafe   = errors.New("unsafe artifact path")
	ErrCorrupt  = errors.New("artifact differs from committed manifest")
	ErrLimit    = errors.New("artifact exceeds size limit")
)

type File struct {
	Name        string
	ContentType string
	SHA256      string
	Truncated   bool
	Data        []byte
}

func Read(dataRoot, attemptID, name string, manifest []runner.Artifact) (File, error) {
	result := File{Name: name, ContentType: "text/plain; charset=utf-8"}
	limit := int64(1024 * 1024)
	switch name {
	case "agent.json":
		limit = 16 * 1024 * 1024
		result.ContentType = "application/json"
	case "agent.stderr.log", "diff.patch", "verifier.log":
	default:
		return result, ErrNotFound
	}
	id, err := uuid.Parse(attemptID)
	if err != nil || id.String() != attemptID {
		return result, ErrUnsafe
	}
	var registered *runner.Artifact
	for i := range manifest {
		if manifest[i].Name == name {
			if registered != nil {
				return result, ErrCorrupt
			}
			registered = &manifest[i]
		}
	}
	if registered == nil {
		return result, ErrNotFound
	}
	if registered.Size < 0 || registered.Size > limit {
		return result, ErrLimit
	}
	if !filepath.IsAbs(dataRoot) || filepath.Clean(dataRoot) != dataRoot {
		return result, ErrUnsafe
	}
	resolved, err := filepath.EvalSymlinks(dataRoot)
	if err != nil || resolved != dataRoot {
		return result, ErrUnsafe
	}
	root, err := os.OpenRoot(dataRoot)
	if err != nil {
		return result, ErrNotFound
	}
	defer root.Close()
	attempt, err := childRoot(root, attemptID)
	if err != nil {
		return result, err
	}
	defer attempt.Close()
	output, err := childRoot(attempt, "output")
	if err != nil {
		return result, err
	}
	defer output.Close()
	info, err := output.Lstat(name)
	if err != nil {
		return result, ErrNotFound
	}
	if !info.Mode().IsRegular() {
		return result, ErrUnsafe
	}
	if info.Size() > limit {
		return result, ErrLimit
	}
	if info.Size() != registered.Size {
		return result, ErrCorrupt
	}
	file, err := output.Open(name)
	if err != nil {
		return result, ErrUnsafe
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return result, ErrUnsafe
	}
	data, err := io.ReadAll(io.LimitReader(file, registered.Size+1))
	if err != nil || int64(len(data)) != registered.Size || domain.SHA256(data) != registered.SHA256 {
		return result, ErrCorrupt
	}
	result.Data, result.SHA256, result.Truncated = data, registered.SHA256, registered.Truncated
	return result, nil
}

func childRoot(parent *os.Root, name string) (*os.Root, error) {
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, ErrNotFound
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, ErrUnsafe
	}
	child, err := parent.OpenRoot(name)
	if err != nil {
		return nil, ErrUnsafe
	}
	opened, err := child.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		child.Close()
		return nil, ErrUnsafe
	}
	return child, nil
}
