package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path"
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

// Resolve the exact versions seen by preflight. The caller owns the fresh
// staging directory and removes it after preview or publication.
func resolveAndStageResourceRefs(
	ctx context.Context,
	store *resources.Store,
	refs, expectedPinned []workflow.ResourceRef,
	input instance.RunAssemblyInput,
	dir string,
) (instance.RunAssemblyInput, []workflow.ResourceRef, error) {
	expected := make(map[string]workflow.ResourceRef, len(expectedPinned))
	for _, p := range expectedPinned {
		expected[p.ID] = p
	}
	stage, err := os.OpenRoot(dir)
	if err != nil {
		return input, nil, err
	}
	defer stage.Close()

	// Only copy sources that need to be merged. Other input paths can go
	// straight to normal assembly without a second pass over the tree.
	var overlap instance.RunAssemblyInput
	base := input
	for _, ref := range refs {
		kind, _, err := resources.ParseID(ref.ID)
		if err != nil {
			return input, nil, err
		}
		switch kind {
		case resources.TypeSkill:
			overlap.SkillsDir, overlap.Skills = base.SkillsDir, base.Skills
			input.SkillsDir, input.Skills = filepath.Join(dir, "skills"), nil
		case resources.TypeRules:
			overlap.RulesDir = base.RulesDir
			input.RulesDir = filepath.Join(dir, "rules")
		case resources.TypeMCP:
			overlap.MCPFile = base.MCPFile
			input.MCPFile = filepath.Join(dir, "mcp.json")
		}
	}
	digests, servers, err := overlap.StageForMerge(stage)
	if err != nil {
		return input, nil, err
	}
	var pinned []workflow.ResourceRef
	var instructions []string
	if strings.TrimSpace(input.Instructions) != "" {
		instructions = append(instructions, input.Instructions)
	}
	for _, ref := range refs {
		reqVer := ref.Version
		exp, hasExpected := expected[ref.ID]
		if hasExpected && reqVer == 0 {
			reqVer = exp.Version
		}
		entry, ver, files, err := store.ReadFiles(ctx, ref.ID, reqVer)
		if err != nil {
			return input, nil, err
		}
		if hasExpected && (ver.Version != exp.Version || ver.SHA256 != exp.SHA256) {
			return input, nil, resourceAssemblyError{"resource_changed_after_preflight",
				fmt.Sprintf("resource %s changed between preflight (v%d %.12s) and pinning (v%d %.12s)", ref.ID, exp.Version, exp.SHA256, ver.Version, ver.SHA256)}
		}
		if ref.SHA256 != "" && ref.SHA256 != ver.SHA256 {
			return input, nil, resourceAssemblyError{"resource_digest_mismatch", fmt.Sprintf("resource %s digest mismatch (expected %s, got %s)", ref.ID, ref.SHA256, ver.SHA256)}
		}
		pinned = append(pinned, workflow.ResourceRef{ID: entry.ID, Version: ver.Version, SHA256: ver.SHA256})

		switch entry.Type {
		case resources.TypeInstructions:
			text := string(files["instructions.md"])
			if !slices.Contains(instructions, text) {
				instructions = append(instructions, text)
			}
		case resources.TypeSkill, resources.TypeRules:
			for _, f := range ver.Files {
				dest := "skills/" + entry.Name + "/" + f.Path
				mode := fs.FileMode(0600)
				if entry.Type == resources.TypeRules {
					dest = "rules/" + entry.Name + "-" + strings.ReplaceAll(f.Path, "/", "-")
				} else if f.Mode == "0700" {
					mode = 0700
				}
				if prev, ok := digests[dest]; ok {
					if prev != f.SHA256 {
						return input, nil, resourceAssemblyError{"resource_conflict", fmt.Sprintf("duplicate resource file %q with differing content", dest)}
					}
					continue
				}
				if err := stageResourceFile(stage, dest, files[f.Path], mode); err != nil {
					return input, nil, err
				}
				digests[dest] = f.SHA256
			}
		case resources.TypeMCP:
			cfg, err := instance.DecodeMCP(files["mcp.json"])
			if err != nil {
				return input, nil, err
			}
			if servers == nil {
				servers = make(map[string]instance.MCPServer)
			}
			for name, srv := range cfg.Servers {
				if prev, ok := servers[name]; ok {
					a, _ := json.Marshal(prev)
					b, _ := json.Marshal(srv)
					if !bytes.Equal(a, b) {
						return input, nil, resourceAssemblyError{"resource_conflict", fmt.Sprintf("duplicate MCP server %q with differing definitions", name)}
					}
				}
				servers[name] = srv
			}
		}
	}
	if len(instructions) > 0 {
		input.Instructions = strings.Join(instructions, "\n\n")
	}
	if servers != nil {
		data, err := json.Marshal(instance.MCPConfig{SchemaVersion: 1, Servers: servers})
		if err != nil {
			return input, nil, err
		}
		if err := stageResourceFile(stage, "mcp.json", data, 0600); err != nil {
			return input, nil, err
		}
	}
	return input, pinned, nil
}

func stageResourceFile(stage *os.Root, name string, data []byte, mode fs.FileMode) error {
	if err := stage.MkdirAll(path.Dir(name), 0700); err != nil {
		return err
	}
	// O_EXCL also detects distinct names that alias on a case-insensitive volume.
	f, err := stage.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_EXCL, mode)
	if errors.Is(err, fs.ErrExist) {
		return resourceAssemblyError{"resource_conflict", fmt.Sprintf("resource file %q collides with another name", name)}
	}
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Close())
}

// Admission and dispatch must use the same merged resource declaration on
// every entry path, including shorthand, registered resources and instances.
func (app application) checkTaskAuditAdmission(ctx context.Context, reg registry.Registration, run workflow.RunRequest, requireResume bool) error {
	if reg.Plugin == nil || app.plugins == nil {
		return nil
	}
	taskID := run.TaskID
	req := buildTaskAuditRequirement(taskID, requireResume, run.BuilderResources)
	if len(req.Needs) == 0 {
		return nil
	}
	report := app.evaluateStaticAudit(ctx, reg, run.BuilderConfig, run.BuilderAuth, nil, "")
	if report.Completeness.AuditStatus != "audited" {
		return resourceAssemblyError{code: "capability_admission_denied", msg: "task " + taskID + " needs verified capabilities, audit is " + report.Completeness.AuditStatus}
	}
	if audit.AdmitTask(report, req, nil).Allowed {
		return nil
	}
	// Only hash other CLI binaries when reporting a rejected selection.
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
