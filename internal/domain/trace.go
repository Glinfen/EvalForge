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
type ListedTraceRevision struct {
	TraceRevision
	Current bool `json:"current"`
}

// Source IDs include an explicit epoch. A replaced/truncated file must never
// reuse an old ID; ingest cursors describe reception order, not event time.
type TraceSource struct {
	SourceID   string `json:"source_id"`
	Path       string `json:"path"`
	Identity   string `json:"identity"`
	FinalSeq   int64  `json:"final_seq"`
	ByteLength int64  `json:"byte_length"`
	SHA256     string `json:"sha256"`
	Truncated  bool   `json:"truncated"`
}
type TraceOffset struct {
	SourceID   string `json:"source_id"`
	Identity   string `json:"identity"`
	ByteOffset int64  `json:"byte_offset"`
	SHA256     string `json:"sha256"`
	Problem    string `json:"problem"`
}
type TraceBatch struct {
	AttemptID              string
	SourceID               string
	Identity               string
	StartOffset, EndOffset int64
	PrefixSHA256           string
	Events                 []TraceEvent
}
type TraceAppend struct {
	Inserted, Duplicates int
	NextCursor           int64
}
type TraceGap struct {
	SourceID string `json:"source_id"`
	First    int64  `json:"first"`
	Last     int64  `json:"last"`
}
type TracePage struct {
	Items         []TraceEvent  `json:"items"`
	NextCursor    int64         `json:"next_cursor"`
	HasMore       bool          `json:"has_more"`
	Completeness  string        `json:"completeness"`
	Sources       []TraceOffset `json:"sources"`
	MissingRanges []TraceGap    `json:"missing_ranges"`
}
type TraceNode struct {
	NodeKey    string          `json:"node_key"`
	NodeOrder  int64           `json:"node_order"`
	TargetKind string          `json:"target_kind"`
	TargetRef  json.RawMessage `json:"target_ref"`
	StepID     int64           `json:"step_id"`
	Error      bool            `json:"error"`
}
type TraceNodePage struct {
	Items      []TraceNode `json:"items"`
	NextCursor string      `json:"next_cursor,omitempty"`
	HasMore    bool        `json:"has_more"`
}

// NativeTraceManifest binds both received spool boundaries and every original
// redacted native/log artifact, including empty files and unparsed tail bytes.
// Converted ATIF is bound separately by the revision's artifact hash.
func NativeTraceManifest(sources []TraceSource, artifacts []ArtifactV2) ([]byte, error) {
	native := []ArtifactV2{}
	for _, a := range artifacts {
		if a.Role != "atif" && a.Role != "trace_manifest" {
			native = append(native, a)
		}
	}
	return CanonicalJSON(struct {
		Sources   []TraceSource `json:"sources"`
		Artifacts []ArtifactV2  `json:"artifacts"`
	}{sources, native})
}
