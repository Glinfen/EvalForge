package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"
)

const CandidateBridge = "harbor-candidate-cli-1"
const CandidateMode = "candidate_unattended_v1"
const CandidateBytes = 128 << 10

// The immutable profile carries the small, offline guest package. Both the
// runner and the verification attempt therefore receive exactly the same bytes.
type CandidateBinding struct {
	SourceSHA string            `json:"source_sha256"`
	SHA       string            `json:"candidate_sha256"`
	Files     map[string]string `json:"files"`
}
type CLIManifest struct {
	Schema        string   `json:"schema"`
	Name          string   `json:"name"`
	Version       string   `json:"version"`
	VersionArgv   []string `json:"version_argv"`
	Argv          []string `json:"argv"`
	UnattendedArg string   `json:"unattended_arg"`
	Wire          string   `json:"wire"`
	EndpointEnv   string   `json:"endpoint_env"`
	TokenEnv      string   `json:"token_env"`
	ModelEnv      string   `json:"model_env"`
	EffortEnv     string   `json:"effort_env"`
	SourceFiles   []string `json:"source_files"`
	Trace         string   `json:"trace"`
}

var candidateName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,48}$`)
var candidateEnv = regexp.MustCompile(`^[A-Z][A-Z0-9_]{1,63}$`)
var guestPathPart = regexp.MustCompile(`^[a-zA-Z0-9_+-][a-zA-Z0-9_.+-]{0,90}$`)

func CandidateName(s string) bool {
	return candidateName.MatchString(s) && !OneOf(s, "patchloop", "codex", "fake", "oracle", "nop")
}
func PackagePath(s string) bool {
	if !fs.ValidPath(s) || s == "." || len(s) > 240 {
		return false
	}
	for _, p := range strings.Split(s, "/") {
		if !guestPathPart.MatchString(p) {
			return false
		}
	}
	return true
}

// Hash a sorted sequence of path NUL hexadecimal-content-hash LF records.
// This is independent of JSON escaping and OS path conventions.
func TreeSHA(files map[string]string) string {
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	h := sha256.New()
	for _, n := range names {
		fmt.Fprintf(h, "%s\x00%s\n", n, SHA256([]byte(files[n])))
	}
	return hex.EncodeToString(h.Sum(nil))
}
func (b CandidateBinding) Manifest() (CLIManifest, error) {
	var m CLIManifest
	invalid := fmt.Errorf("invalid candidate CLI package")
	if !SHA256Pattern.MatchString(b.SourceSHA) || len(b.Files) == 0 || len(b.Files) > 64 || b.SHA != TreeSHA(b.Files) {
		return m, invalid
	}
	total := 0
	for n, v := range b.Files {
		total += len(v)
		if !PackagePath(n) || (n != "adapter.json" && !strings.HasPrefix(n, "guest/") && !strings.HasPrefix(n, "source/")) || !utf8.ValidString(v) || strings.ContainsRune(v, 0) || total > CandidateBytes {
			return m, invalid
		}
	}
	raw := []byte(b.Files["adapter.json"])
	if !json.Valid(raw) || DecodeStrict(raw, &m) != nil || m.Schema != "acp.cli/1" || !CandidateName(m.Name) || !CatalogName.MatchString(m.Version) || !OneOf(m.Wire, "chat", "responses") {
		return m, invalid
	}
	if len(m.Argv) < 2 || len(m.Argv) > 48 || len(m.VersionArgv) < 1 || len(m.VersionArgv) > 24 || m.Argv[0] != m.VersionArgv[0] || m.UnattendedArg == "" || strings.ContainsAny(m.UnattendedArg, "{}") || !slices.Contains(m.Argv[1:], m.UnattendedArg) || !slices.Contains(m.Argv, "{instruction_file}") {
		return m, invalid
	}
	env := map[string]bool{}
	for _, v := range []string{m.EndpointEnv, m.TokenEnv, m.ModelEnv, m.EffortEnv} {
		if !candidateEnv.MatchString(v) || env[v] || OneOf(v, "PATH", "HOME", "LD_PRELOAD", "LD_LIBRARY_PATH", "PYTHONPATH", "BASH_ENV", "ENV", "ACP_TRACE_DIR") {
			return m, invalid
		}
		env[v] = true
	}
	for _, args := range [][]string{m.Argv, m.VersionArgv} {
		for _, a := range args {
			if a == "" || len(a) > 512 || strings.ContainsAny(a, "\x00\r\n") {
				return m, invalid
			}
			if strings.ContainsAny(a, "{}") && a != "{instruction_file}" {
				p, ok := strings.CutPrefix(a, "{package}/")
				if _, exists := b.Files[p]; !ok || !exists || p == "adapter.json" {
					return m, invalid
				}
			}
		}
	}
	if m.Trace != "" && (!PackagePath(m.Trace) || path.Base(m.Trace) != m.Trace || m.Trace != "trajectory.json") {
		return m, invalid
	}
	sources := map[string]bool{}
	for _, p := range m.SourceFiles {
		_, ok := b.Files["source/"+p]
		if !PackagePath(p) || !ok || sources[p] {
			return m, invalid
		}
		sources[p] = true
	}
	for n := range b.Files {
		if p, ok := strings.CutPrefix(n, "source/"); ok && !sources[p] {
			return m, invalid
		}
	}
	return m, nil
}
