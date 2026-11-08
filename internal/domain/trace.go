package domain

import "encoding/json"

const (
	MaxRawTraceBytes    int64 = 64 * 1024 * 1024
	MaxArtifactBytes    int64 = 256 * 1024 * 1024
	MaxRunBytes         int64 = 1024 * 1024 * 1024
	MaxTraceInlineBytes       = 16 * 1024
	MaxTraceBatchEvents       = 50
	MaxTraceBatchBytes        = 256 * 1024
)

type Owner struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

func (o Owner) Valid() bool { return OneOf(o.Kind, "attempt", "grade") && ValidID(o.ID) }

type ArtifactV2 struct {
	ID               string `json:"artifact_id"`
	Owner            Owner  `json:"owner"`
	Role             string `json:"role"`
	Path             string `json:"path"`
	Size             int64  `json:"size"`
	SHA256           string `json:"sha256"`
	State            string `json:"state"`
	RedactionVersion string `json:"redaction_version"`
}

func (a ArtifactV2) Valid() bool {
	return ValidID(a.ID) && a.Owner.Valid() && a.Role != "" && safePath(a.Path) && a.Size >= 0 && a.Size <= MaxArtifactBytes && SHA256Pattern.MatchString(a.SHA256) && OneOf(a.State, "staged", "published", "missing", "quarantined") && a.RedactionVersion != ""
}

type TraceEvent struct {
	AttemptID string          `json:"attempt_id"`
	SourceID  string          `json:"source_id"`
	SourceSeq int64           `json:"source_seq"`
	IngestSeq int64           `json:"ingest_seq"`
	SHA256    string          `json:"sha256"`
	Payload   json.RawMessage `json:"payload"`
}
type TraceRevision struct {
	ID                   string `json:"id"`
	AttemptID            string `json:"attempt_id"`
	NativeManifestSHA256 string `json:"native_manifest_sha256"`
	ConverterRevision    string `json:"converter_revision"`
	ATIFSchema           string `json:"atif_schema"`
	ArtifactID           string `json:"artifact_id"`
	ArtifactSHA256       string `json:"artifact_sha256"`
	Coverage             string `json:"coverage"`
}
