package runner

import (
	"context"
	"errors"
	"github.com/google/uuid"
	"sort"
	"strings"
)

type Lifecycle interface {
	Runner
	Recover(context.Context, Execution) (Result, bool, error)
	Remove(context.Context, Execution) error
}
type ContainerRef struct{ ID, AttemptID string }

// Inventory is for post-commit cleanup only; never infer a business state from
// these labels. Each removal must reload the database and re-inspect identity.
func (d *Docker) Inventory(ctx context.Context, after string) ([]ContainerRef, string, error) {
	raw, err := d.CLI.Run(ctx, nil, "ps", "-a", "--no-trunc", "--filter", "label=acp.deployment_id="+d.DeploymentID, "--filter", "label=acp.attempt_id", "--format", `{{.ID}} {{.Label "acp.attempt_id"}}`)
	if err != nil {
		return nil, "", err
	}
	lines := strings.FieldsFunc(strings.TrimSpace(string(raw)), func(r rune) bool { return r == '\n' })
	sort.Strings(lines)
	out := []ContainerRef{}
	next := ""
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) != 2 || !containerID.MatchString(fields[0]) {
			return nil, "", errors.New("invalid managed container inventory")
		}
		id, err := uuid.Parse(fields[1])
		if err != nil || id.String() != fields[1] {
			continue
		}
		if fields[0] <= after {
			continue
		}
		out = append(out, ContainerRef{fields[0], fields[1]})
		if len(out) == 100 {
			next = fields[0]
			break
		}
	}
	return out, next, nil
}
