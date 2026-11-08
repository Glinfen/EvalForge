package runner

import (
	"agentcontrolplane/internal/domain"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
)

func (d *Docker) collect(e Execution) (Result, bool, error) {
	root, err := d.root(e)
	if err != nil {
		return Result{}, false, err
	}
	defer root.Close()
	dir := e.Attempt.ID + "/output"
	info, err := root.Lstat(dir + "/result.json")
	if errors.Is(err, os.ErrNotExist) {
		return Result{}, false, nil
	}
	if err != nil {
		return Result{}, false, err
	}
	failure := func(category string) (Result, bool, error) { return Failure(e, category), true, nil }
	if info.Size() > 16*1024*1024 {
		return failure("artifact_limit")
	}
	raw, err := readBounded(root, dir+"/result.json", 16*1024*1024)
	if err != nil {
		return failure("protocol_error")
	}
	// Python includes a redacted error_message; it is not exposed in the API.
	major, versionErr := domain.Version(raw, "protocol_version")
	if versionErr != nil || major != 1 {
		return failure("protocol_error")
	}
	var envelope struct {
		Result
		ErrorMessage *string `json:"error_message"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&envelope) != nil || decoder.Decode(new(any)) != io.EOF {
		return failure("protocol_error")
	}
	if envelope.ProtocolVersion == "" {
		envelope.ProtocolVersion = "1.0"
	}
	if envelope.Result.Validate(e) != nil {
		return failure("protocol_error")
	}
	r := envelope.Result
	if len(r.Artifacts) != 4 {
		return failure("protocol_error")
	}
	for _, a := range r.Artifacts {
		info, err := root.Lstat(dir + "/" + a.Name)
		if err != nil {
			return failure("artifact_corrupt")
		}
		limit := int64(1024 * 1024)
		if a.Name == "agent.json" {
			limit = 16 * 1024 * 1024
		}
		if info.Size() > limit {
			return failure("artifact_limit")
		}
		data, err := readBounded(root, dir+"/"+a.Name, a.Size)
		if err != nil || int64(len(data)) != a.Size || domain.SHA256(data) != a.SHA256 {
			return failure("artifact_corrupt")
		}
	}
	return r, true, nil
}
