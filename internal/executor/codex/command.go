package codex

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/GilbertXD/CSM/internal/executor"
)

const sandbox = "workspace-write"
const approval = "never"

func securityDefaults() executor.SecurityBoundary {
	return executor.SecurityBoundary{
		NativeSandboxEnforced: true, SandboxMode: sandbox, NetworkIsolated: true, ApprovalMode: approval,
		Notes: []string{"Tool calls have network isolation. Codex CLI needs upstream model connectivity and may need OAuth refresh connectivity."},
	}
}

var sessionIDPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,127}$`)

func validatePolicy(policy executor.Policy, caps executor.Capabilities, resources ...executor.ManagedResources) error {
	if err := executor.ValidatePolicy(caps, policy, resources...); err != nil {
		return err
	}
	return executor.ValidateSecurityDefaults(securityDefaults(), policy)
}

func (cfg Config) writableDirs(workspace string) ([]string, error) {
	var desktop string
	if home, err := os.UserHomeDir(); err == nil {
		desktop = filepath.Join(home, ".codex")
	}
	dirs := make([]string, 0, len(cfg.ExtraWritableDirs))
	for _, dir := range append([]string{workspace}, cfg.ExtraWritableDirs...) {
		if err := executor.ValidateWorkspace(dir); err != nil {
			return nil, err
		}
		absolute, err := filepath.Abs(dir)
		if err != nil {
			return nil, err
		}
		if filepath.Dir(absolute) == absolute || (desktop != "" && (directoryWithin(absolute, desktop) || directoryWithin(desktop, absolute))) {
			return nil, &executor.ExecutionError{Outcome: executor.OutcomePolicyUnsupported, Kind: executor.FailurePolicyUnsupported,
				Message: "Codex writable directories must exclude the filesystem root and host .codex directory"}
		}
		dirs = append(dirs, absolute)
	}
	return dirs[1:], nil
}

func (cfg Config) args(req executor.ExecuteRequest, files runFiles, writableDirs []string) []string {
	args := []string{"exec", "-s", sandbox, "-C", req.Workspace, "--add-dir", files.tmp}
	for _, dir := range writableDirs {
		args = append(args, "--add-dir", dir)
	}
	args = append(args, "--ignore-user-config", "--ignore-rules")
	if enabled(cfg.SkipGitRepoCheck) {
		args = append(args, "--skip-git-repo-check")
	}
	for _, feature := range []string{"api_key_model_discovery", "plugins", "apps", "hooks", "skill_search"} {
		args = append(args, "--disable", feature)
	}
	if req.Session.Action == executor.SessionActionContinue {
		args = append(args, "resume")
	}
	args = append(args,
		"-c", `sandbox_mode="`+sandbox+`"`,
		"-c", "sandbox_workspace_write.network_access=false",
		"-c", `approval_policy="`+approval+`"`,
		"-c", "notify=[]",
		"-c", "features.memories=false",
		"-c", "features.chronicle=false",
		"-c", "check_for_update_on_startup=false",
	)
	if !enabled(cfg.AllowProjectDocs) {
		args = append(args, "-c", "project_doc_max_bytes=0")
	}
	if req.Policy.Model != "" {
		if strings.HasPrefix(req.Policy.Model, "-") {
			args = append(args, "--model="+req.Policy.Model)
		} else {
			args = append(args, "-m", req.Policy.Model)
		}
	}
	if req.Policy.Effort != "" {
		// A JSON string with HTML escaping disabled is also a TOML basic
		// string, with the exception of DEL, which TOML requires escaped.
		var literal bytes.Buffer
		encoder := json.NewEncoder(&literal)
		encoder.SetEscapeHTML(false)
		_ = encoder.Encode(req.Policy.Effort)
		quoted := strings.ReplaceAll(strings.TrimSpace(literal.String()), "\x7f", `\u007f`)
		args = append(args, "-c", "model_reasoning_effort="+quoted)
	}
	args = append(args, "--json", "--output-schema", files.schema, "-o", files.output)
	if req.Session.Action == executor.SessionActionContinue {
		args = append(args, req.Session.SessionID)
	}
	return append(args, "-")
}

func (cfg Config) boundary(workspace string) executor.SecurityBoundary {
	notes := []string{
		"The Codex tool sandbox disables network access. The Codex CLI still communicates with the model API.",
		"OAuth uses a private credential copy. Tokens may refresh in the copy, while the account and its limits remain shared.",
	}
	if enabled(cfg.AllowProjectDocs) {
		notes = append(notes, "Project AGENTS.md instructions are enabled under the mandatory sandbox policy.")
	} else {
		notes = append(notes, "Project AGENTS.md loading is disabled.")
	}
	boundary := securityDefaults()
	boundary.WorkspacePath, boundary.Notes = workspace, notes
	return boundary
}
