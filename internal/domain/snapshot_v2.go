package domain

import (
	"encoding/json"
	"fmt"
	"github.com/google/uuid"
)

type SnapshotV2 struct {
	SchemaVersion    string          `json:"schema_version"`
	DatasetVersionID string          `json:"dataset_version_id"`
	ManifestSHA256   string          `json:"manifest_sha256"`
	SourceSHA256     string          `json:"source_sha256"`
	Case             CaseV2          `json:"case"`
	ProfileID        string          `json:"profile_id"`
	Config           ProfileConfigV2 `json:"config"`
	ConfigSHA256     string          `json:"config_sha256"`
	SourceKind       string          `json:"source_kind"`
}

func ValidID(id string) bool {
	v, e := uuid.Parse(id)
	return e == nil && v.String() == id && v != uuid.Nil
}
func (s SnapshotV2) Validate() error {
	if s.SchemaVersion != ProtocolV2 || !ValidID(s.DatasetVersionID) || !ValidID(s.ProfileID) || !SHA256Pattern.MatchString(s.ManifestSHA256) || !SHA256Pattern.MatchString(s.SourceSHA256) {
		return fmt.Errorf("invalid snapshot identity")
	}
	if err := s.Config.Validate(s.SourceKind); err != nil {
		return err
	}
	if err := (ManifestV2{SchemaVersion: ProtocolV2, SuiteID: "snapshot", Revision: "fixed", Tasks: []CaseV2{s.Case}}).Validate(); err != nil {
		return err
	}
	raw, err := CanonicalJSON(s.Config)
	if err != nil || SHA256(raw) != s.ConfigSHA256 {
		return fmt.Errorf("profile fingerprint mismatch")
	}
	return nil
}
func BuildSnapshotV2(d DatasetV2, caseID string, p ProfileV2) (json.RawMessage, string, error) {
	if err := d.Manifest.Validate(); err != nil {
		return nil, "", err
	}
	if !p.Enabled {
		return nil, "", fmt.Errorf("profile disabled")
	}
	if d.Manifest.Harbor != nil && p.SourceKind != "real" {
		return nil, "", fmt.Errorf("native Harbor task requires a real profile")
	}
	for _, c := range d.Manifest.Tasks {
		if c.ID == caseID {
			source := d.SourceSHA256
			if d.Role == RegressionRole {
				source = d.Members[caseID].SourceSHA256
			}
			s := SnapshotV2{ProtocolV2, d.ID, d.ManifestSHA256, source, c, p.ID, p.Config, p.ConfigSHA256, p.SourceKind}
			if err := s.Validate(); err != nil {
				return nil, "", err
			}
			raw, err := CanonicalJSON(s)
			return raw, SHA256(raw), err
		}
	}
	return nil, "", fmt.Errorf("case not found")
}

// The return value is one of the two concrete versioned types. Callers must
// dispatch before applying validation; v2 never enters legacy validators.
func ParseProfile(raw []byte, kind string) (any, error) {
	v, err := Version(raw, "schema_version")
	if err != nil {
		return nil, err
	}
	if v == 2 {
		var c ProfileConfigV2
		if err = DecodeStrict(raw, &c); err == nil {
			err = c.Validate(kind)
		}
		return c, err
	}
	var c ProfileConfig
	if err = json.Unmarshal(raw, &c); err == nil {
		err = c.Validate(kind)
	}
	return c, err
}
func ParseDataset(raw []byte) (any, error) {
	v, err := Version(raw, "schema_version")
	if err != nil {
		return nil, err
	}
	if v == 2 {
		var m ManifestV2
		if err = DecodeStrict(raw, &m); err == nil {
			err = m.Validate()
		}
		return m, err
	}
	var m Manifest
	if err = json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	if m.SchemaVersion == "" {
		m.SchemaVersion = "1.0"
	}
	return m, m.Validate()
}
func ParseSnapshot(raw []byte) (any, error) {
	v, err := Version(raw, "schema_version")
	if err != nil {
		return nil, err
	}
	if v == 2 {
		var s SnapshotV2
		if err = DecodeStrict(raw, &s); err == nil {
			err = s.Validate()
		}
		return s, err
	}
	var s Snapshot
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	major, versionErr := Version(fields["config"], "schema_version")
	if versionErr != nil || major != 1 {
		return nil, ErrProtocolVersion
	}
	if err = json.Unmarshal(raw, &s); err == nil {
		err = s.Config.Validate(s.SourceKind)
	}
	return s, err
}
