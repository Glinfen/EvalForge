package service

import (
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/store"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// The deployment gate is shared by a profile, while actual task and install
// images are checked for each member that the operator may select.
func (s *Service) refreshMemberHealth(ctx context.Context, st *store.Store, data catalogState, probe ReadinessProbe) error {
	bindings, err := st.MemberResourceImages(ctx, s.deployment())
	if err != nil {
		return err
	}
	evaluatorImages := map[string]string{}
	for _, e := range data.evaluators {
		if !e.UsesModel {
			evaluatorImages[e.Name+"@"+e.Revision] = e.Image
		}
	}
	seen := map[string]bool{}
	actual, production := probe.(WorkerReadinessProbe)
	for _, p := range data.profiles {
		prep := data.preparations[p.ID]
		if prep == nil || p.SourceKind != "real" {
			continue
		}
		for _, d := range data.datasets {
			if d.Role == domain.RegressionRole {
				continue // The preflight follows each member's physical task dataset.
			}
			legacy := p.Config.CandidateCLI == nil && slices.Contains(prep.Evidence.DatasetManifestSHA256s, d.ManifestSHA256)
			for _, c := range d.Manifest.Tasks {
				k := store.MemberKey{d.ID, p.ID, c.ID}
				layers, confirmed := bindings[k]
				if !legacy && !confirmed {
					continue
				}
				images := append([]string{c.EnvironmentImage, evaluatorImages[c.VerifierRevision]}, layers...)
				slices.Sort(images)
				images = slices.Compact(images)
				spec := strings.Join(images, "/")
				ok, measured := seen[spec]
				if !measured {
					if production && actual.localImageIDs != nil {
						ok = true
						for _, i := range images {
							if !domain.ImagePattern.MatchString(i) || !actual.localImageIDs[i] {
								ok = false
								break
							}
						}
					} else {
						state, _ := probe.CheckResources(ctx, images)
						ok = state == "ready"
					}
					seen[spec] = ok
				}
				if ok && production {
					f, err := os.Stat(filepath.Join(s.DataRoot, "tasks", d.SourceSHA256, filepath.FromSlash(c.TaskPath), "task.toml"))
					ok = err == nil && f.Mode().IsRegular()
				}
				if err := st.PutMemberHealth(ctx, s.deployment(), k, ok); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
