package datasets

import (
	"agentcontrolplane/internal/domain"
	"embed"
	"encoding/json"
	"fmt"
)

//go:embed mvp/*.json
var files embed.FS

func MVP() ([]byte, string, error) {
	raw, err := files.ReadFile("mvp/manifest.json")
	if err != nil {
		return nil, "", err
	}
	metadata, err := files.ReadFile("mvp/source.json")
	if err != nil {
		return nil, "", err
	}
	var source struct {
		ManifestSHA256 string `json:"manifest_sha256"`
		SourceSHA256   string `json:"source_sha256"`
	}
	if err = json.Unmarshal(metadata, &source); err != nil {
		return nil, "", err
	}
	if domain.SHA256(raw) != source.ManifestSHA256 {
		return nil, "", fmt.Errorf("embedded manifest fingerprint mismatch")
	}
	return raw, source.SourceSHA256, nil
}
