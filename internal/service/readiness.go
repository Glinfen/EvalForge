package service

import (
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/platform"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/store"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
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
	meterChain                  []string
	CLI                         runner.Commander
	DataRoot                    string
	MinFreeDiskBytes            uint64
	CredentialAllowlist         map[string]bool
	localImageIDs               map[string]bool
	MeterHealth, Deployment     string
	meterAccount, meterProvider string
}

// Keep the positive local-ID inventory for this scan only. Registry digest
// references and IDs absent from the listing still go through Docker inspect.
func (p WorkerReadinessProbe) forScan(ctx context.Context) ReadinessProbe {
	if p.MeterHealth != "" {
		req, err := http.NewRequestWithContext(ctx, "GET", p.MeterHealth, nil)
		if err == nil {
			res, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
			if err == nil {
				var v struct {
					Account, Provider, Deployment string
					Chain                         []string `json:"certificate_chain"`
				}
				if res.StatusCode == 200 && json.NewDecoder(res.Body).Decode(&v) == nil && v.Deployment == p.Deployment {
					p.meterAccount = v.Account
					p.meterProvider = v.Provider
					p.meterChain = v.Chain
				}
				res.Body.Close()
			}
		}
	}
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
	if p.MeterHealth != "" {
		return p.CredentialAllowlist[reference] && reference == p.meterAccount
	}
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
	if s.HarborImage != "" {
		if err = s.refreshMemberHealth(ctx, st, data, probe); err != nil {
			return err
		}
	}
	for _, p := range data.profiles {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r := domain.Readiness{DeploymentID: s.deployment(), ProfileID: p.ID, ConfigSHA256: p.ConfigSHA256, ExecutorImage: p.Config.ExecutorImage, AdapterVersion: p.Config.Versions.Adapter, CredentialState: "unknown", ResourceState: "unknown", ReasonCodes: []string{}, CheckedAt: time.Now().UTC(), PreparationSHA256: preparationHash(data.preparations[p.ID])}
		if p.Config.Validate(p.SourceKind) == nil {
			images, ok := preparationImages(p, data.preparations[p.ID], data)
			if s.HarborImage != "" {
				images = []string{p.Config.ExecutorImage}
				ok = data.preparations[p.ID] != nil
			}
			if ok {
				r.ResourceState, r.ReasonCodes = probe.CheckResources(ctx, images)
			} else {
				r.ResourceState = "not_ready"
				r.ReasonCodes = []string{"preparation_incomplete"}
			}
			// Fake never probes a credential or a remote meter.
			r.CredentialState = "configured"
			if p.SourceKind == "real" {
				switch actual, production := probe.(WorkerReadinessProbe); {
				case !probe.HasCredential(p.Config.CredentialRef):
					r.CredentialState = "unconfigured"
				case production && actual.MeterHealth != "" && (actual.meterProvider != p.Config.Provider || p.Config.Metering == nil || !p.Config.Metering.Trusts(actual.meterChain)):
					r.ResourceState = "not_ready"
					r.ReasonCodes = append(r.ReasonCodes, "meter_route_unverified")
				}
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
