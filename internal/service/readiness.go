package service

import (
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/platform"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/store"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const ReadinessRefreshInterval = 30 * time.Second

type ReadinessProbe interface {
	HasCredential(string) bool
	CheckResources(context.Context, []string) (string, []string)
}
type WorkerReadinessProbe struct {
	CLI                 runner.Commander
	DataRoot            string
	MinFreeDiskBytes    uint64
	CredentialAllowlist map[string]bool
	localImageIDs       map[string]bool
}

// Keep the positive local-ID inventory for this scan only. Registry digest
// references and IDs absent from the listing still go through Docker inspect.
func (p WorkerReadinessProbe) forScan(ctx context.Context) ReadinessProbe {
	if p.CLI == nil {
		p.CLI = runner.DockerCLI{}
	}
	out, err := p.CLI.Run(ctx, nil, "image", "ls", "--all", "--no-trunc", "--quiet")
	if err == nil {
		p.localImageIDs = map[string]bool{}
		for _, id := range strings.Fields(string(out)) {
			p.localImageIDs[id] = true
		}
	}
	return p
}

func (p WorkerReadinessProbe) HasCredential(reference string) bool {
	return p.CredentialAllowlist[reference] && os.Getenv(reference) != ""
}
func (p WorkerReadinessProbe) CheckResources(ctx context.Context, images []string) (string, []string) {
	if !filepath.IsAbs(p.DataRoot) {
		return "not_ready", []string{"data_root_unavailable"}
	}
	info, err := os.Lstat(p.DataRoot)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "not_ready", []string{"data_root_unavailable"}
	}
	file, err := os.CreateTemp(p.DataRoot, ".acp-readiness-*")
	if err != nil {
		return "not_ready", []string{"data_root_unavailable"}
	}
	_, writeErr := file.Write([]byte("readiness"))
	syncErr := file.Sync()
	closeErr := file.Close()
	removeErr := os.Remove(file.Name())
	if writeErr != nil || syncErr != nil || closeErr != nil || removeErr != nil {
		return "not_ready", []string{"data_root_unavailable"}
	}
	free, err := platform.FreeDiskBytes(p.DataRoot)
	if err != nil {
		return "unknown", []string{"disk_check_unavailable"}
	}
	minimum := p.MinFreeDiskBytes
	if minimum == 0 {
		minimum = 1 << 30
	}
	if free < minimum {
		return "not_ready", []string{"disk_low"}
	}
	cli := p.CLI
	if cli == nil {
		cli = runner.DockerCLI{}
	}
	var inspect []string
	for _, image := range images {
		if !domain.ImagePattern.MatchString(image) {
			return "not_ready", []string{"image_unavailable"}
		}
		if !p.localImageIDs[image] {
			inspect = append(inspect, image)
		}
	}
	// One Docker CLI startup per image can exhaust the refresh window before
	// the second agent is visited. Docker fails the batch if any image is absent.
	for group := range slices.Chunk(inspect, 64) {
		args := append([]string{"image", "inspect", "--format", "{{.Id}}", "--"}, group...)
		if _, err = cli.Run(ctx, nil, args...); err != nil {
			return "not_ready", []string{"image_unavailable"}
		}
	}
	return "ready", []string{}
}
func preparationHash(p *domain.Preparation) string {
	if p == nil {
		return ""
	}
	raw, err := domain.CanonicalJSON(p)
	if err != nil {
		return ""
	}
	return domain.SHA256(raw)
}
func preparationImages(p domain.ProfileV2, prep *domain.Preparation, data catalogState) ([]string, bool) {
	if prep == nil {
		return nil, false
	}
	images := map[string]bool{p.Config.ExecutorImage: true}
	for _, hash := range prep.Evidence.DatasetManifestSHA256s {
		found := false
		for _, d := range data.datasets {
			if hash != d.ManifestSHA256 {
				continue
			}
			found = true
			for _, c := range d.Manifest.Tasks {
				images[c.EnvironmentImage] = true
				matched := false
				for _, e := range data.evaluators {
					if c.VerifierRevision == e.Name+"@"+e.Revision && !e.UsesModel {
						images[e.Image] = true
						matched = true
					}
				}
				if !matched {
					return nil, false
				}
			}
		}
		if !found {
			return nil, false
		}
	}
	result := []string{}
	for image := range images {
		result = append(result, image)
	}
	return result, true
}
func (s *Service) RefreshReadiness(ctx context.Context, probe ReadinessProbe) error {
	if probe == nil {
		return errors.New("readiness probe missing")
	}
	data, err := s.loadCatalog(ctx)
	if err != nil {
		return err
	}
	if p, ok := probe.(interface {
		forScan(context.Context) ReadinessProbe
	}); ok {
		probe = p.forScan(ctx)
	}
	st := store.New(s.Pool)
	for _, p := range data.profiles {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r := domain.Readiness{DeploymentID: s.deployment(), ProfileID: p.ID, ConfigSHA256: p.ConfigSHA256, ExecutorImage: p.Config.ExecutorImage, AdapterVersion: p.Config.Versions.Adapter, CredentialState: "unknown", ResourceState: "unknown", ReasonCodes: []string{}, CheckedAt: time.Now().UTC(), PreparationSHA256: preparationHash(data.preparations[p.ID])}
		if p.Config.Validate(p.SourceKind) == nil {
			// Fake never calls HasCredential, even when arbitrary variables exist.
			if p.SourceKind == "fake" || probe.HasCredential(p.Config.CredentialRef) {
				r.CredentialState = "configured"
			} else {
				r.CredentialState = "unconfigured"
			}
			images, ok := preparationImages(p, data.preparations[p.ID], data)
			if ok {
				r.ResourceState, r.ReasonCodes = probe.CheckResources(ctx, images)
			} else {
				r.ResourceState = "not_ready"
				r.ReasonCodes = []string{"preparation_incomplete"}
			}
		}
		if err = st.PutReadiness(ctx, r); err != nil {
			return err
		}
	}
	return nil
}
func (s *Service) RunReadiness(ctx context.Context, probe ReadinessProbe) {
	ticker := time.NewTicker(ReadinessRefreshInterval)
	defer ticker.Stop()
	for {
		scan, cancel := context.WithTimeout(ctx, 25*time.Second)
		err := s.RefreshReadiness(scan, probe)
		cancel()
		if err != nil && ctx.Err() == nil {
			slog.Warn("worker readiness refresh deferred")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
