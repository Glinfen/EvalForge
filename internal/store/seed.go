package store

import (
	"agentcontrolplane/datasets"
	"agentcontrolplane/internal/domain"
	"context"
	"errors"
	"strings"
)

func (s *Store) SeedMVP(ctx context.Context, imageID string) (domain.Dataset, []domain.Profile, error) {
	return s.SeedMVPRevision(ctx, imageID, "1")
}

// Revisions are explicit and immutable: a new runner image requires a new
// revision, while existing Task snapshots continue to reference the old one.
func (s *Store) SeedMVPRevision(ctx context.Context, imageID, revision string) (domain.Dataset, []domain.Profile, error) {
	if strings.TrimSpace(revision) == "" || strings.TrimSpace(revision) != revision || len(revision) > 128 {
		return domain.Dataset{}, nil, errors.New("invalid default profile revision")
	}
	raw, source, err := datasets.MVP()
	if err != nil {
		return domain.Dataset{}, nil, err
	}
	d, err := s.SeedDataset(ctx, raw, source)
	if err != nil {
		return d, nil, err
	}
	profiles := []domain.Profile{}
	for _, name := range []string{"fake_baseline", "fake_candidate"} {
		scenarios := map[string]string{}
		for i, c := range d.Manifest.Tasks {
			scenario := "success"
			if name == "fake_baseline" && i%3 == 1 {
				scenario = "test_failure"
			}
			if name == "fake_baseline" && i%3 == 2 {
				scenario = "protocol_error"
			}
			if name == "fake_candidate" && i == 4 {
				scenario = "test_failure"
			}
			scenarios[c.ID] = scenario
		}
		p, err := s.SeedProfile(ctx, domain.Profile{Name: name, Revision: revision, RunnerImageID: imageID, SourceKind: "fake", Enabled: true,
			Config: domain.ProfileConfig{Budget: domain.Budget{MaxSteps: 24, AgentSeconds: 300, VerifierSeconds: 120, HardSeconds: 480, MaxCostUSD: "1.00"}, Scenarios: scenarios}})
		if err != nil {
			return d, nil, err
		}
		profiles = append(profiles, p)
	}
	return d, profiles, nil
}
