package service

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"agentcontrolplane/internal/domain"
)

var errSourceChanged = errors.New("source_changed")
var credentialLiteral = regexp.MustCompile(`(?i)-----BEGIN [A-Z ]*PRIVATE KEY-----|\b(sk-[a-z0-9_-]{18,}|gh[pousr]_[a-z0-9]{20,}|AKIA[A-Z0-9]{16})\b|(?:api[_-]?key|access[_-]?token|password|client[_-]?secret)\s*[:=]\s*["'][A-Za-z0-9/+_.=-]{12,}["']`)

type sourceSnapshot struct {
	Files    map[string]string `json:"files"`
	Excluded []string          `json:"excluded"`
}

func safeSourceLocation(p string) bool {
	return domain.PackagePath(p) && filepath.IsLocal(filepath.FromSlash(p))
}
func safeSourceFile(name string) bool {
	n := strings.ToLower(name)
	if domain.OneOf(n, "auth.json", "token.json", "tokens.json", "keyring.json", "kubeconfig.yaml") || strings.Contains(n, "secret") || strings.Contains(n, "credential") || strings.Contains(n, "password") || strings.HasSuffix(n, ".lock") {
		return false
	}
	return domain.OneOf(filepath.Ext(n), ".py", ".go", ".rs", ".ts", ".tsx", ".js", ".mjs", ".cjs", ".md", ".toml", ".sh", ".json", ".yaml", ".yml", ".txt")
}
func sameSource(a, b os.FileInfo) bool {
	return os.SameFile(a, b) && a.Mode() == b.Mode() && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}
func snapshotSource(base, relative string) (sourceSnapshot, error) {
	out := sourceSnapshot{Files: map[string]string{}, Excluded: []string{}}
	if base == "" || !filepath.IsAbs(base) || !safeSourceLocation(relative) {
		return out, errors.New("invalid_source_path")
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return out, errors.New("source_root_unavailable")
	}
	defer root.Close()
	type anchor struct {
		parent *os.Root
		name   string
		info   os.FileInfo
	}
	var chain []anchor
	for _, part := range strings.Split(relative, "/") {
		info, e := root.Lstat(part)
		if e != nil || !info.IsDir() {
			return out, errors.New("source_path_unavailable")
		}
		child, e := root.OpenRoot(part)
		if e != nil {
			return out, errSourceChanged
		}
		defer child.Close()
		opened, e := child.Stat(".")
		if e != nil || !os.SameFile(info, opened) {
			return out, errSourceChanged
		}
		chain = append(chain, anchor{root, part, info})
		root = child
	}
	visited, total := 0, 0
	observed := map[string]os.FileInfo{}
	var walk func(*os.Root, string) error
	walk = func(dir *os.Root, prefix string) error {
		info, e := dir.Stat(".")
		if e != nil {
			return e
		}
		observed[filepath.Join(prefix, ".")] = info
		f, e := dir.Open(".")
		if e != nil {
			return e
		}
		defer f.Close()
		for {
			entries, readErr := f.ReadDir(128)
			for _, ent := range entries {
				visited++
				if visited > 5000 {
					return errors.New("source_entry_limit")
				}
				name := ent.Name()
				p := filepath.ToSlash(filepath.Join(prefix, name))
				info, e := dir.Lstat(name)
				if e != nil {
					return errSourceChanged
				}
				if !domain.PackagePath(p) || domain.OneOf(name, "node_modules", "vendor", "__pycache__", "dist", "build", "target", "venv") || info.Mode()&os.ModeSymlink != 0 || !(info.IsDir() || info.Mode().IsRegular()) {
					out.Excluded = append(out.Excluded, p)
					continue
				}
				if info.IsDir() {
					child, e := dir.OpenRoot(name)
					if e != nil {
						return errSourceChanged
					}
					actual, e := child.Stat(".")
					if e == nil && !os.SameFile(actual, info) {
						e = errSourceChanged
					}
					if e == nil {
						e = walk(child, p)
					}
					child.Close()
					if e != nil {
						return e
					}
					continue
				}
				if !safeSourceFile(name) || info.Size() > 256<<10 {
					out.Excluded = append(out.Excluded, p)
					continue
				}
				file, e := openSourceFile(dir, name)
				if e != nil {
					return errSourceChanged
				}
				actual, e := file.Stat()
				if e != nil || !sameSource(actual, info) {
					file.Close()
					return errSourceChanged
				}
				if linkedSource(file, actual) {
					file.Close()
					out.Excluded = append(out.Excluded, p)
					continue
				}
				data, e := io.ReadAll(io.LimitReader(file, info.Size()+1))
				last, se := file.Stat()
				file.Close()
				if e != nil || se != nil || !sameSource(info, last) || int64(len(data)) != info.Size() {
					return errSourceChanged
				}
				observed[p] = info
				if !utf8.Valid(data) || strings.ContainsRune(string(data), 0) || credentialLiteral.Match(data) {
					out.Excluded = append(out.Excluded, p)
					continue
				}
				total += len(data)
				if total > 4<<20 || len(out.Files) >= 768 {
					return errors.New("source_size_limit")
				}
				out.Files[p] = string(data)
			}
			if readErr == io.EOF {
				break
			}
			if readErr != nil {
				return readErr
			}
		}
		return nil
	}
	if err = walk(root, ""); err != nil {
		return out, err
	}
	for _, a := range chain {
		current, e := a.parent.Lstat(a.name)
		if e != nil || !sameSource(current, a.info) {
			return out, errSourceChanged
		}
	}
	for p, info := range observed {
		current, e := root.Lstat(filepath.FromSlash(p))
		if e != nil || !sameSource(info, current) {
			return out, errSourceChanged
		}
	}
	if len(out.Files) == 0 {
		return out, errors.New("source_has_no_supported_text")
	}
	sort.Strings(out.Excluded)
	return out, nil
}
