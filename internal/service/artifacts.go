package service

import (
	"context"
	"encoding/json"
	"errors"

	"agentcontrolplane/internal/artifacts"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/store"
)

func (s *Service) Artifact(ctx context.Context, id, name string) (artifacts.File, error) {
	id, err := normalizeID(id)
	if err != nil {
		return artifacts.File{}, err
	}
	a, err := store.New(s.Pool).Attempt(ctx, id)
	if err != nil {
		return artifacts.File{}, translate(err)
	}
	if a.ProtocolMajor == 2 {
		return artifacts.File{}, problem(404, "not_found", "resource not found")
	}
	if !a.State.Terminal() {
		return artifacts.File{}, problem(409, "artifact_not_ready", "attempt is not terminal")
	}
	var manifest []runner.Artifact
	if len(a.ArtifactManifest) > 0 {
		if err = json.Unmarshal(a.ArtifactManifest, &manifest); err != nil {
			return artifacts.File{}, translate(err)
		}
	}
	f, err := artifacts.Read(s.DataRoot, id, name, manifest)
	switch {
	case err == nil:
		return f, nil
	case errors.Is(err, artifacts.ErrNotFound):
		return f, problem(404, "artifact_not_found", "artifact is not registered or unavailable")
	case errors.Is(err, artifacts.ErrLimit):
		return f, problem(413, "artifact_limit", "artifact exceeds the download limit")
	default:
		return f, problem(409, "artifact_unavailable", "artifact path or committed checksum failed verification")
	}
}
