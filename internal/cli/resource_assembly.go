package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/GilbertXD/CSM/internal/executor/audit"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/internal/instance"
	"github.com/GilbertXD/CSM/internal/resources"
	"github.com/GilbertXD/CSM/internal/workflow"
)

type resourceAssemblyError struct {
	code string
	msg  string
}

func (e resourceAssemblyError) Error() string     { return e.msg }
func (e resourceAssemblyError) ErrorCode() string { return e.code }

func parseResourceRefFlags(flags *flag.FlagSet) ([]workflow.ResourceRef, error) {
	raw := flagValue[[]string](flags, "resource-ref")
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]workflow.ResourceRef, 0, len(raw))
	seen := map[string]bool{}
	for _, spec := range raw {
		id, verStr, hasVer := strings.Cut(strings.TrimSpace(spec), "@")
		if _, _, err := resources.ParseID(id); err != nil {
			return nil, fmt.Errorf("invalid --resource-ref %q: %w", spec, err)
		}
		var ver int
		if hasVer {
			v, err := strconv.Atoi(strings.TrimPrefix(verStr, "v"))
			if err != nil || v < 1 {
				return nil, fmt.Errorf("invalid version in --resource-ref %q", spec)
			}
			ver = v
		}
		if seen[id] {
			return nil, fmt.Errorf("duplicate --resource-ref %q", id)
		}
		seen[id] = true
		out = append(out, workflow.ResourceRef{ID: id, Version: ver})
	}
	return out, nil
}

// resolveAndStageResourceRefs resolves ResourceRefs from the user resource
// store, checks preflight-to-pin digest stability when expectedPinned is set,
// merges with any legacy RunAssemblyInput (detecting name collisions with
// differing content), and stages verified copies into a disposable temp dir.
func resolveAndStageResourceRefs(
	ctx context.Context,
	store *resources.Store,
	refs []workflow.ResourceRef,
	expectedPinned []workflow.ResourceRef,
	baseInput instance.RunAssemblyInput,
) (instance.RunAssemblyInput, []workflow.ResourceRef, []string, func(), error) {
	noop := func() {}
	if len(refs) == 0 {
		var transports []string
		if baseInput.MCPFile != "" {
			if data, err := os.ReadFile(baseInput.MCPFile); err == nil {
				if cfg, err := instance.DecodeMCP(data); err == nil {
					for _, srv := range cfg.Servers {
						transports = append(transports, srv.Transport)
					}
				}
			}
		}
		return baseInput, nil, transports, noop, nil
	}

	expectedByID := make(map[string]workflow.ResourceRef, len(expectedPinned))
	for _, p := range expectedPinned {
		expectedByID[p.ID] = p
	}

	tmpDir, err := os.MkdirTemp("", "csm-res-stage-")
	if err != nil {
		return instance.RunAssemblyInput{}, nil, nil, noop, err
	}
	cleanup := func() { _ = os.RemoveAll(tmpDir) }
	if err := os.Chmod(tmpDir, 0o700); err != nil {
		cleanup()
		return instance.RunAssemblyInput{}, nil, nil, noop, err
	}

	merged := baseInput
	var pinned []workflow.ResourceRef
	var instructionParts []string
	if strings.TrimSpace(baseInput.Instructions) != "" {
		instructionParts = append(instructionParts, baseInput.Instructions)
	}

	skillsStage := filepath.Join(tmpDir, "skills")
	hasStagedSkills := false
	stagedSkillDigests := map[string]string{}

	rulesStage := filepath.Join(tmpDir, "rules")
	hasStagedRules := false
	stagedRuleDigests := map[string]string{}

	mergedMCP := map[string]instance.MCPServer{}
	hasStagedMCP := false
	var mcpTransports []string

	// Pre-populate MCP servers from legacy baseInput.MCPFile if present.
	if baseInput.MCPFile != "" {
		data, err := os.ReadFile(baseInput.MCPFile)
		if err != nil {
			cleanup()
			return instance.RunAssemblyInput{}, nil, nil, noop, err
		}
		cfg, err := instance.DecodeMCP(data)
		if err != nil {
			cleanup()
			return instance.RunAssemblyInput{}, nil, nil, noop, err
		}
		maps.Copy(mergedMCP, cfg.Servers)
		hasStagedMCP = true
	}

	// Pre-populate skills from legacy baseInput.SkillsDir if also using skill refs.
	hasSkillRef := slices.ContainsFunc(refs, func(r workflow.ResourceRef) bool { return strings.HasPrefix(r.ID, "skill/") })
	if hasSkillRef && baseInput.SkillsDir != "" {
		if err := copyLegacyDirToStage(baseInput.SkillsDir, skillsStage, baseInput.Skills, stagedSkillDigests); err != nil {
			cleanup()
			return instance.RunAssemblyInput{}, nil, nil, noop, err
		}
		hasStagedSkills = true
	}

	// Pre-populate rules from legacy baseInput.RulesDir if also using rules refs.
	hasRuleRef := slices.ContainsFunc(refs, func(r workflow.ResourceRef) bool { return strings.HasPrefix(r.ID, "rules/") })
	if hasRuleRef && baseInput.RulesDir != "" {
		if err := copyLegacyDirToStage(baseInput.RulesDir, rulesStage, nil, stagedRuleDigests); err != nil {
			cleanup()
			return instance.RunAssemblyInput{}, nil, nil, noop, err
		}
		hasStagedRules = true
	}

	for _, ref := range refs {
		reqVer := ref.Version
		if exp, ok := expectedByID[ref.ID]; ok && reqVer == 0 {
			reqVer = exp.Version
		}
		entry, ver, files, err := store.ReadFiles(ctx, ref.ID, reqVer)
		if err != nil {
			cleanup()
			return instance.RunAssemblyInput{}, nil, nil, noop, err
		}
		if exp, ok := expectedByID[ref.ID]; ok {
			if ver.Version != exp.Version || ver.SHA256 != exp.SHA256 {
				cleanup()
				return instance.RunAssemblyInput{}, nil, nil, noop, resourceAssemblyError{
					code: "resource_changed_after_preflight",
					msg:  fmt.Sprintf("resource %s changed between preflight (v%d %s) and pinning (v%d %s); refusing silent switch", ref.ID, exp.Version, exp.SHA256[:12], ver.Version, ver.SHA256[:12]),
				}
			}
		}
		if ref.SHA256 != "" && ref.SHA256 != ver.SHA256 {
			cleanup()
			return instance.RunAssemblyInput{}, nil, nil, noop, resourceAssemblyError{
				code: "resource_digest_mismatch",
				msg:  fmt.Sprintf("resource %s digest mismatch (expected %s, got %s)", ref.ID, ref.SHA256, ver.SHA256),
			}
		}
		pinned = append(pinned, workflow.ResourceRef{
			ID:      entry.ID,
			Version: ver.Version,
			SHA256:  ver.SHA256,
		})

		switch entry.Type {
		case resources.TypeInstructions:
			text := string(files["instructions.md"])
			if !slices.Contains(instructionParts, text) {
				instructionParts = append(instructionParts, text)
			}

		case resources.TypeSkill:
			hasStagedSkills = true
			for _, f := range ver.Files {
				rel := entry.Name + "/" + f.Path
				data := files[f.Path]
				sum := fmt.Sprintf("%x", sha256.Sum256(data))
				if prev, exists := stagedSkillDigests[rel]; exists {
					if prev != sum {
						cleanup()
						return instance.RunAssemblyInput{}, nil, nil, noop, resourceAssemblyError{
							code: "resource_conflict",
							msg:  fmt.Sprintf("duplicate skill file %q with differing content", rel),
						}
					}
					continue
				}
				stagedSkillDigests[rel] = sum
				dest := filepath.Join(skillsStage, filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
					cleanup()
					return instance.RunAssemblyInput{}, nil, nil, noop, err
				}
				mode := fs.FileMode(0o600)
				if f.Mode == "0700" {
					mode = 0o700
				}
				if err := os.WriteFile(dest, data, mode); err != nil {
					cleanup()
					return instance.RunAssemblyInput{}, nil, nil, noop, err
				}
			}

		case resources.TypeRules:
			hasStagedRules = true
			for _, f := range ver.Files {
				rel := entry.Name + "-" + strings.ReplaceAll(f.Path, "/", "-")
				data := files[f.Path]
				sum := fmt.Sprintf("%x", sha256.Sum256(data))
				if prev, exists := stagedRuleDigests[rel]; exists {
					if prev != sum {
						cleanup()
						return instance.RunAssemblyInput{}, nil, nil, noop, resourceAssemblyError{
							code: "resource_conflict",
							msg:  fmt.Sprintf("duplicate rule file %q with differing content", rel),
						}
					}
					continue
				}
				stagedRuleDigests[rel] = sum
				dest := filepath.Join(rulesStage, rel)
				if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
					cleanup()
					return instance.RunAssemblyInput{}, nil, nil, noop, err
				}
				if err := os.WriteFile(dest, data, 0o600); err != nil {
					cleanup()
					return instance.RunAssemblyInput{}, nil, nil, noop, err
				}
			}

		case resources.TypeMCP:
			hasStagedMCP = true
			cfg, err := instance.DecodeMCP(files["mcp.json"])
			if err != nil {
				cleanup()
				return instance.RunAssemblyInput{}, nil, nil, noop, err
			}
			for srvName, srv := range cfg.Servers {
				if prev, exists := mergedMCP[srvName]; exists {
					b1, _ := json.Marshal(prev)
					b2, _ := json.Marshal(srv)
					if !bytes.Equal(b1, b2) {
						cleanup()
						return instance.RunAssemblyInput{}, nil, nil, noop, resourceAssemblyError{
							code: "resource_conflict",
							msg:  fmt.Sprintf("duplicate MCP server %q with differing definitions", srvName),
						}
					}
					continue
				}
				mergedMCP[srvName] = srv
			}
		}
	}

	if len(instructionParts) > 0 {
		merged.Instructions = strings.Join(instructionParts, "\n\n")
	}
	if hasStagedSkills {
		merged.SkillsDir = skillsStage
		merged.Skills = nil // all selected skills are already materialized in skillsStage
	}
	if hasStagedRules {
		merged.RulesDir = rulesStage
	}
	if hasStagedMCP {
		for _, srv := range mergedMCP {
			mcpTransports = append(mcpTransports, srv.Transport)
		}
		mcpBytes, err := json.Marshal(instance.MCPConfig{SchemaVersion: 1, Servers: mergedMCP})
		if err != nil {
			cleanup()
			return instance.RunAssemblyInput{}, nil, nil, noop, err
		}
		mcpPath := filepath.Join(tmpDir, "mcp.json")
		if err := os.WriteFile(mcpPath, mcpBytes, 0o600); err != nil {
			cleanup()
			return instance.RunAssemblyInput{}, nil, nil, noop, err
		}
		merged.MCPFile = mcpPath
	}

	return merged, pinned, mcpTransports, cleanup, nil
}

func copyLegacyDirToStage(srcDir, destDir string, selectedSkills []string, digests map[string]string) error {
	return filepath.WalkDir(srcDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() == ".DS_Store" {
			return err
		}
		rel, err := filepath.Rel(srcDir, path)
		if err != nil {
			return err
		}
		slashRel := filepath.ToSlash(rel)
		if len(selectedSkills) > 0 {
			top, _, _ := strings.Cut(slashRel, "/")
			if !slices.Contains(selectedSkills, top) {
				return nil
			}
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		digests[slashRel] = fmt.Sprintf("%x", sha256.Sum256(data))
		target := filepath.Join(destDir, rel)
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o600)
	})
}

// checkTaskAuditAdmission verifies per-capability and per-subtype audit status
// before model dispatch whenever an audit record exists for the executor.
func (app application) checkTaskAuditAdmission(
	ctx context.Context,
	taskID string,
	reg registry.Registration,
	rawConfig json.RawMessage,
	authSel registry.AuthSelector,
	requireResume bool,
	input instance.RunAssemblyInput,
	base *instance.Instance,
	mcpTransports []string,
) error {
	if reg.Plugin == nil || app.plugins == nil {
		return nil
	}
	report := app.evaluateStaticAudit(ctx, reg, rawConfig, authSel, nil, "")

	hasInst := input.Instructions != "" || (base != nil && base.Definition().Resources.PromptEnabled)
	hasRules := input.RulesDir != ""
	hasSkills := input.SkillsDir != "" || (base != nil && base.Definition().Resources.SkillsEnabled)
	hasMCP := input.MCPFile != "" || (base != nil && base.Definition().Resources.MCPEnabled)
	req := buildTaskAuditRequirement(taskID, executorPolicySpec{requireSessionResume: requireResume}, managedResourceSpec{
		hasInstructions: hasInst, hasRules: hasRules, hasSkills: hasSkills, hasMCP: hasMCP,
	}, mcpTransports)
	if len(req.Needs) == 0 {
		return nil
	}
	if report.Completeness.AuditStatus != "audited" {
		return resourceAssemblyError{code: "capability_admission_denied", msg: "task " + taskID + " needs verified capabilities, audit is " + report.Completeness.AuditStatus}
	}
	// Collect alternative executors for helpful non-downgrading error output.
	var alts []audit.ExecutorAlternative
	for _, other := range app.registry.List() {
		if other.Name == reg.Name {
			continue
		}
		alts = append(alts, audit.ExecutorAlternative{
			Name:   other.Name,
			Report: app.evaluateStaticAudit(ctx, other, other.DefaultConfig(), registry.AuthSelector{}, nil, ""),
		})
	}
	admission := audit.AdmitTask(report, req, alts)
	if admission.Allowed {
		return nil
	}
	var reasons []string
	for _, v := range admission.Violations {
		reasons = append(reasons, fmt.Sprintf("%s (%s): %s", v.Capability, v.Status, v.Reason))
	}
	msg := fmt.Sprintf("task %s capability admission denied on executor %s: %s", taskID, reg.Name, strings.Join(reasons, "; "))
	if len(admission.Alternatives) > 0 {
		msg += fmt.Sprintf(" (compatible executors: %s)", strings.Join(admission.Alternatives, ", "))
	}
	return resourceAssemblyError{code: "capability_admission_denied", msg: msg}
}
