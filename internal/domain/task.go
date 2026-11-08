package domain

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"time"
)

type Task struct {
	ProtocolMajor    int             `json:"-"`
	ID               string          `json:"id"`
	DatasetVersionID string          `json:"dataset_version_id"`
	CaseID           string          `json:"case_id"`
	ProfileID        string          `json:"profile_id"`
	InputSnapshot    json.RawMessage `json:"input_snapshot"`
	InputSHA256      string          `json:"input_sha256"`
	CreatedAt        time.Time       `json:"created_at"`
}

// JSON canonicalization v1: sorted object keys, UTF-8, compact separators, no
// HTML escaping, no trailing newline. Decimal budgets are strings, not floats.
func CanonicalJSON(value any) ([]byte, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var decoded any
	if err = d.Decode(&decoded); err != nil {
		return nil, err
	}
	if err = d.Decode(new(any)); err != io.EOF {
		return nil, fmt.Errorf("multiple JSON values")
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err = enc.Encode(decoded); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func SHA256(data []byte) string { sum := sha256.Sum256(data); return hex.EncodeToString(sum[:]) }

type Snapshot struct {
	DatasetVersionID string        `json:"dataset_version_id"`
	ManifestSHA256   string        `json:"manifest_sha256"`
	SourceSHA256     string        `json:"source_sha256"`
	Case             Case          `json:"case"`
	ProfileID        string        `json:"profile_id"`
	Config           ProfileConfig `json:"config"`
	ConfigSHA256     string        `json:"config_sha256"`
	RunnerImageID    string        `json:"runner_image_id"`
	SourceKind       string        `json:"source_kind"`
}

func BuildSnapshot(dataset Dataset, caseID string, profile Profile) (json.RawMessage, string, error) {
	definition, err := dataset.Case(caseID)
	if err != nil {
		return nil, "", err
	}
	if !profile.Enabled {
		return nil, "", fmt.Errorf("profile disabled")
	}
	if err := profile.Config.Validate(profile.SourceKind); err != nil {
		return nil, "", err
	}
	data, err := CanonicalJSON(Snapshot{dataset.ID, dataset.ManifestSHA256, dataset.SourceSHA256, definition,
		profile.ID, profile.Config, profile.ConfigSHA256, profile.RunnerImageID, profile.SourceKind})
	if err != nil {
		return nil, "", err
	}
	return data, SHA256(data), nil
}
