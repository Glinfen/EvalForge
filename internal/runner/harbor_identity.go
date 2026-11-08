package runner

import (
	"agentcontrolplane/internal/domain"
	"strings"
)

// UUIDs remain hyphenated in protocols/SQL. Docker identity uses the same
// compact owner encoding as the TASK-01 bridge, without changing either schema.
func HarborProject(deployment string, owner domain.Owner, role string) string {
	return "acp-" + deployment + "-" + owner.Kind + "-" + strings.ReplaceAll(owner.ID, "-", "") + "-" + role
}
