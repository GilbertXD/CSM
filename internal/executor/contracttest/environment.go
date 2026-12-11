package contracttest

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/acceptance"
	"github.com/GilbertXD/CSM/internal/executor/registry"
)

// RunEnvironment exercises the acceptance engine against a controlled
// executor. The default assembly and session callbacks are test fixtures.
func RunEnvironment(t *testing.T, req acceptance.Request) acceptance.Report {
	t.Helper()
	req.ControlledOffline = true
	req.Mode = registry.VerificationOffline
	if req.Assemble == nil {
		req.Assemble = assembleFixture
	}
	if req.NewSessionRun == nil {
		req.NewSessionRun = newFixtureRun
	}
	report := acceptance.Run(t.Context(), req)
	for _, gate := range report.Gates {
		if gate.Status != registry.GatePassed {
			t.Errorf("%s %s = %s, %s", gate.ID, gate.Name, gate.Status, strings.Join(gate.Limitations, " "))
		}
	}
	if !report.Summary.OK || report.Summary.LiveAuthVerified || report.Auth.LiveAuthVerified ||
		len(report.Gates) != 8 || !slices.Contains(report.Gates[6].Checks, registry.GateCheck{Name: registry.LiveAuthProbeCheck, Status: registry.GateUnverified}) {
		t.Errorf("unexpected offline verification summary: %+v", report.Summary)
	}
	return report
}

type fixtureConflict struct{}

func (fixtureConflict) Error() string     { return "duplicate fixture resource" }
func (fixtureConflict) ErrorCode() string { return "resource_conflict" }

func assembleFixture(_ context.Context, req acceptance.AssemblyRequest) (acceptance.Assembly, error) {
	instance, dir := filepath.Join(req.Root, "stored-instance"), filepath.Join(req.Root, "config")
	assembly := acceptance.Assembly{InstanceDir: instance, ConfigDir: dir}
	for _, path := range []string{instance, dir} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			return assembly, err
		}
	}
	write := func(path string, data []byte) (string, error) {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return "", err
		}
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			return "", fixtureConflict{}
		}
		if err != nil {
			return "", err
		}
		_, err = file.Write(data)
		return fmt.Sprintf("%x", sha256.Sum256(data)), errors.Join(err, file.Close())
	}
	if _, err := write(filepath.Join(instance, "prompt.md"), []byte(req.Instance.Instructions)); err != nil {
		return assembly, err
	}
	resources := &assembly.Resources
	assembly.SystemInstruction = req.Instance.Instructions + req.Run.Instructions
	if assembly.SystemInstruction != "" {
		resources.InstructionsFile = filepath.Join(dir, "instructions.md")
		var err error
		resources.InstructionsDigest, err = write(resources.InstructionsFile, []byte(assembly.SystemInstruction))
		if err != nil {
			return assembly, err
		}
	}
	servers := make(map[string]json.RawMessage)
	for _, layer := range []acceptance.Layer{req.Instance, req.Run} {
		for _, item := range []struct {
			source  string
			name    string
			dir     *string
			digests *map[string]string
		}{
			{layer.RulesDir, "rules", &resources.RulesDir, &resources.RuleDigests},
			{layer.SkillsDir, "skills", &resources.SkillsDir, &resources.SkillDigests},
		} {
			if item.source == "" {
				continue
			}
			*item.dir = filepath.Join(dir, item.name)
			if *item.digests == nil {
				*item.digests = make(map[string]string)
			}
			err := fs.WalkDir(os.DirFS(item.source), ".", func(relative string, entry fs.DirEntry, err error) error {
				if err != nil || entry.IsDir() {
					return err
				}
				data, err := os.ReadFile(filepath.Join(item.source, relative))
				if err != nil {
					return err
				}
				digest, err := write(filepath.Join(*item.dir, relative), data)
				(*item.digests)[relative] = digest
				return err
			})
			if err != nil {
				return assembly, err
			}
		}
		if layer.MCPFile == "" {
			continue
		}
		data, err := os.ReadFile(layer.MCPFile)
		if err != nil {
			return assembly, err
		}
		var cfg struct{ Servers map[string]json.RawMessage }
		if err := json.Unmarshal(data, &cfg); err != nil {
			return assembly, err
		}
		for name, server := range cfg.Servers {
			if _, exists := servers[name]; exists {
				return assembly, fixtureConflict{}
			}
			servers[name] = server
			resources.MCPServerNames = append(resources.MCPServerNames, name)
		}
	}
	if len(servers) != 0 {
		resources.MCPFile, resources.MCPEnabled = filepath.Join(dir, "mcp.json"), true
		slices.Sort(resources.MCPServerNames)
		data, err := json.Marshal(map[string]any{"schema_version": 1, "servers": servers})
		if err != nil {
			return assembly, err
		}
		resources.MCPDigest, err = write(resources.MCPFile, data)
		if err != nil {
			return assembly, err
		}
	}
	return assembly, nil
}

func newFixtureRun(_ context.Context, req acceptance.SessionRunRequest) (acceptance.SessionRun, error) {
	config, sessions, artifacts := filepath.Join(req.Root, "config"), filepath.Join(req.Root, "sessions"), filepath.Join(req.Root, "artifacts")
	for _, path := range []string{config, sessions, artifacts} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			return acceptance.SessionRun{}, err
		}
	}
	nextStep, nextEnv := 1, 1
	return acceptance.SessionRun{
		Allocate: func(_ context.Context, ref executor.SessionRef) (acceptance.Step, error) {
			env := ref.EnvID
			if ref.Action == executor.SessionActionNew {
				env = fmt.Sprintf("env-%03d", nextEnv)
				nextEnv++
				if err := os.Mkdir(filepath.Join(sessions, env), 0o700); err != nil {
					return acceptance.Step{}, err
				}
			}
			if !strings.HasPrefix(env, "env-") || filepath.Base(env) != env {
				return acceptance.Step{}, errors.New("invalid fixture environment ID")
			}
			id := fmt.Sprintf("step-%03d", nextStep)
			nextStep++
			step := filepath.Join(artifacts, id)
			if err := os.Mkdir(step, 0o700); err != nil {
				return acceptance.Step{}, err
			}
			return acceptance.Step{ID: id, EnvID: env, Dirs: executor.ExecutionDirs{
				InstanceConfigDir: config, SessionDataDir: filepath.Join(sessions, env), StepArtifactDir: step,
			}}, nil
		},
		Cleanup: func(context.Context) error {
			entries, err := os.ReadDir(artifacts)
			if err != nil {
				return err
			}
			for _, entry := range entries {
				held, err := executor.ProbeStepProcessLock(filepath.Join(artifacts, entry.Name()))
				if err != nil {
					return err
				}
				if held {
					return acceptance.ErrCleanupLocked
				}
			}
			return os.RemoveAll(req.Root)
		},
	}, nil
}
