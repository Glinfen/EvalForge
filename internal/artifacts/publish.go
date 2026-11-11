package artifacts

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"agentcontrolplane/internal/domain"
	"github.com/google/uuid"
)

// OpenControlled traverses each directory without accepting symlinks, then
// retains the verified descriptor. Callers never reopen a checked pathname.
func OpenControlled(directory, relative string) (*os.File, error) {
	if path.Clean(relative) != relative || relative == "." || strings.HasPrefix(relative, "/") || strings.ContainsAny(relative, "\\:\x00") {
		return nil, ErrUnsafe
	}
	parts := strings.Split(relative, "/")
	for _, p := range parts {
		if p == ".." || p == "" {
			return nil, ErrUnsafe
		}
	}
	root, err := safeRoot(directory)
	if err != nil {
		return nil, err
	}
	defer func() { root.Close() }()
	for _, p := range parts[:len(parts)-1] {
		child, err := childRoot(root, p)
		if err != nil {
			return nil, err
		}
		root.Close()
		root = child
	}
	return openRegular(root, parts[len(parts)-1])
}
func safeRoot(directory string) (*os.Root, error) {
	resolved, err := filepath.EvalSymlinks(directory)
	if err != nil {
		return nil, ErrNotFound
	}
	if !filepath.IsAbs(directory) || filepath.Clean(directory) != directory || resolved != directory {
		return nil, ErrUnsafe
	}
	return os.OpenRoot(directory)
}
func openRegular(root *os.Root, name string) (*os.File, error) {
	before, err := root.Lstat(name)
	if err != nil {
		return nil, ErrNotFound
	}
	if !before.Mode().IsRegular() {
		return nil, ErrUnsafe
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, ErrUnsafe
	}
	after, err := f.Stat()
	if err != nil || !after.Mode().IsRegular() || !os.SameFile(before, after) {
		f.Close()
		return nil, ErrUnsafe
	}
	return f, nil
}
func verify(f *os.File, size int64, hash string) error {
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return ErrUnsafe
	}
	if size < 0 || size > domain.MaxArtifactBytes {
		return ErrLimit
	}
	if st.Size() != size {
		return ErrCorrupt
	}
	h := sha256.New()
	n, err := io.CopyBuffer(h, io.LimitReader(f, size+1), make([]byte, 64*1024))
	if err != nil || n != size || hex.EncodeToString(h.Sum(nil)) != hash {
		return ErrCorrupt
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return nil
}

// Publish copies an immutable snapshot. It never renames over an existing
// published ID: a retry must prove those bytes still match the same manifest.
// The caller confirms writers stopped (or supplies a closed snapshot) first.
func Publish(ownerRoot, source string, a domain.ArtifactV2) (err error) {
	if !a.Valid() || a.Path != "published/"+a.ID || a.State != "published" {
		return ErrUnsafe
	}
	in, err := OpenControlled(ownerRoot, source)
	if err != nil {
		return err
	}
	defer in.Close()
	if a.Role == "raw_trace" && a.Size > domain.MaxRawTraceBytes {
		return ErrLimit
	}
	if err = verify(in, a.Size, a.SHA256); err != nil {
		return err
	}
	root, err := safeRoot(ownerRoot)
	if err != nil {
		return err
	}
	defer root.Close()
	if err = root.Mkdir("published", 0750); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	published, err := childRoot(root, "published")
	if err != nil {
		return err
	}
	defer published.Close()
	if f, err := openRegular(published, a.ID); err == nil {
		defer f.Close()
		return verify(f, a.Size, a.SHA256)
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	temp := ".pending-" + uuid.NewString()
	out, err := published.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer func() { out.Close(); published.Remove(temp) }()
	h := sha256.New()
	n, err := io.CopyBuffer(io.MultiWriter(out, h), io.LimitReader(in, a.Size+1), make([]byte, 64*1024))
	if err != nil {
		return err
	}
	if n != a.Size || hex.EncodeToString(h.Sum(nil)) != a.SHA256 {
		return ErrCorrupt
	}
	if err = out.Sync(); err != nil {
		return err
	}
	if err = out.Chmod(0440); err != nil {
		return err
	}
	if err = out.Close(); err != nil {
		return err
	}
	if err = published.Link(temp, a.ID); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return err
		}
		f, e := openRegular(published, a.ID)
		if e != nil {
			return e
		}
		defer f.Close()
		return verify(f, a.Size, a.SHA256)
	}
	if runtime.GOOS != "windows" {
		dir, e := published.Open(".")
		if e != nil {
			return e
		}
		defer dir.Close()
		return dir.Sync()
	}
	return nil
}

type Download struct {
	io.ReadCloser
	Size        int64
	SHA256      string
	Name        string
	ContentType string
}
type limitedFile struct {
	*io.LimitedReader
	file *os.File
}

func (f *limitedFile) Close() error { return f.file.Close() }
func OpenPublished(ownerRoot string, a domain.ArtifactV2) (Download, error) {
	var out Download
	f, err := OpenPublishedFile(ownerRoot, a)
	if err != nil {
		return out, err
	}
	contentType := "application/octet-stream"
	if domain.OneOf(a.Role, "atif", "trace_manifest", "workspace_manifest", "verifier_record") {
		contentType = "application/json"
	}
	return Download{ReadCloser: &limitedFile{io.LimitReader(f, a.Size).(*io.LimitedReader), f}, Size: a.Size, SHA256: a.SHA256, Name: a.ID, ContentType: contentType}, nil
}

// OpenPublishedFile retains the descriptor verified by size/hash for bounded
// archive/schema readers that require random access. Caller must close it.
func OpenPublishedFile(ownerRoot string, a domain.ArtifactV2) (*os.File, error) {
	if !a.Valid() || a.State != "published" || a.Path != "published/"+a.ID {
		return nil, ErrUnsafe
	}
	f, err := OpenControlled(ownerRoot, a.Path)
	if err != nil {
		return nil, err
	}
	if err = verify(f, a.Size, a.SHA256); err != nil {
		f.Close()
		return nil, err
	}
	// Hash check and HTTP stream share this descriptor. A pathname replacement
	// after this point cannot substitute a different inode in the response.
	return f, nil
}

// WriteRecoverySnapshot seals a small controller-produced partial manifest. It
// is separate from the executor's original result and never overwrites it.
func WriteRecoverySnapshot(ownerRoot, id string, data []byte) (string, error) {
	if !domain.ValidID(id) || len(data) > domain.MaxProtocolBytes {
		return "", ErrUnsafe
	}
	root, err := safeRoot(ownerRoot)
	if err != nil {
		return "", err
	}
	defer root.Close()
	control, err := childRoot(root, "control")
	if err != nil {
		return "", err
	}
	defer control.Close()
	name := "trace-" + id + ".json"
	if f, e := openRegular(control, name); e == nil {
		defer f.Close()
		return "control/" + name, verify(f, int64(len(data)), domain.SHA256(data))
	} else if !errors.Is(e, ErrNotFound) {
		return "", e
	}
	temp := ".pending-" + uuid.NewString()
	out, err := control.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	defer func() { out.Close(); control.Remove(temp) }()
	if _, err = out.Write(data); err != nil {
		return "", err
	}
	if err = out.Sync(); err != nil {
		return "", err
	}
	if err = out.Close(); err != nil {
		return "", err
	}
	if err = control.Link(temp, name); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return "", err
		}
		f, e := openRegular(control, name)
		if e != nil {
			return "", e
		}
		defer f.Close()
		if e = verify(f, int64(len(data)), domain.SHA256(data)); e != nil {
			return "", e
		}
	}
	if runtime.GOOS != "windows" {
		dir, e := control.Open(".")
		if e != nil {
			return "", e
		}
		defer dir.Close()
		if e = dir.Sync(); e != nil {
			return "", e
		}
	}
	return "control/" + name, nil
}
