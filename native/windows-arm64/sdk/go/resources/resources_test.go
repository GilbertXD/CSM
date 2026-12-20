package resources_test

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"github.com/GilbertXD/CSM/sdk/go/hostfs"
	"github.com/GilbertXD/CSM/sdk/go/resources"
)

func put(t *testing.T, path, data string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
}

func TestVerifyFileAndTree(t *testing.T) {
	dir := t.TempDir()
	nested := filepath.Join(dir, "nested")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(nested, "rule")
	digest := put(t, file, "rule")
	expected := map[string]string{"nested/rule": digest}
	if data, err := resources.VerifyFile(file, digest); err != nil || string(data) != "rule" {
		t.Fatalf("VerifyFile: %s %v", data, err)
	}
	if err := resources.VerifyTree(dir, expected); err != nil {
		t.Fatal(err)
	}
	if _, err := resources.VerifyFile(file, "bad digest"); err == nil {
		t.Fatal("invalid digest accepted")
	}
	for _, tc := range []struct {
		name   string
		change func(*testing.T)
	}{
		{"unexpected", func(t *testing.T) { put(t, filepath.Join(dir, "extra"), "extra") }},
		{"modified", func(t *testing.T) { put(t, file, "modified") }},
		{"missing", func(t *testing.T) {}},
		{"symlink", func(t *testing.T) {
			outside := filepath.Join(t.TempDir(), "rule")
			put(t, outside, "rule")
			if err := os.Symlink(outside, file); err != nil {
				t.Fatal(err)
			}
			if _, err := resources.VerifyFile(file, digest); err == nil {
				t.Fatal("symlink accepted")
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name != "unexpected" {
				if err := os.Remove(file); err != nil {
					t.Fatal(err)
				}
			}
			tc.change(t)
			if err := resources.VerifyTree(dir, expected); err == nil {
				t.Fatal("changed tree accepted")
			}
			if tc.name == "unexpected" {
				if err := os.Remove(filepath.Join(dir, "extra")); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				put(t, file, "rule")
			}
		})
	}
	link := filepath.Join(t.TempDir(), "tree-link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(link)
	if err := resources.VerifyTree(link, expected); err == nil {
		t.Fatal("symlinked tree accepted")
	}
}

func TestDecodeMCP(t *testing.T) {
	valid := `{"schema_version":1,"servers":{"local":{"transport":"stdio","command":"/usr/bin/tool","args":["--example"],"env_vars":["API_TOKEN"]},"remote":{"transport":"http","url":"https://example.test/mcp"}}}`
	if cfg, err := resources.DecodeMCP([]byte(valid)); err != nil || len(cfg.Servers) != 2 {
		t.Fatalf("%+v %v", cfg, err)
	}
	for _, server := range []string{
		`{"transport":"unix"}`, `{"transport":"stdio","command":"tool","unknown":1}`,
		`{"transport":"stdio","command":"KEY=abc"}`, `{"transport":"stdio","command":"tool","args":["--token=secret"]}`,
		`{"transport":"http","url":"https://user:secret@example.test"}`,
		`{"transport":"http","url":"https://example.test/?api_key=abc"}`,
	} {
		raw := fmt.Sprintf(`{"schema_version":1,"servers":{"invalid":%s}}`, server)
		if _, err := resources.DecodeMCP([]byte(raw)); err == nil {
			t.Fatalf("accepted invalid declaration %s", raw)
		}
	}
}

func TestLoadAndStageSnapshot(t *testing.T) {
	config, session, workspace := t.TempDir(), filepath.Join(t.TempDir(), "session"), t.TempDir()
	if err := hostfs.Mkdir(session, 0o700); err != nil {
		t.Fatal(err)
	}
	instruction := filepath.Join(config, "instructions.md")
	mcp := filepath.Join(config, "mcp.json")
	rules, skills := filepath.Join(config, "rules"), filepath.Join(config, "skills")
	for _, dir := range []string{rules, skills} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	res := cepp.ManagedResources{InstructionsFile: instruction, InstructionsDigest: put(t, instruction, "prompt"),
		RulesDir: rules, RuleDigests: map[string]string{"rule": put(t, filepath.Join(rules, "rule"), "rule")},
		SkillsDir: skills, SkillDigests: map[string]string{"skill": put(t, filepath.Join(skills, "skill"), "skill")},
		MCPFile: mcp, MCPDigest: put(t, mcp, `{"schema_version":1,"servers":{"local":{"transport":"stdio","command":"tool"}}}`),
		MCPEnabled: true, MCPServerNames: []string{"local"}}
	snapshot, err := resources.LoadSnapshot("prompt", res)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resources.DecodeMCPFile(mcp, res.MCPDigest); err != nil {
		t.Fatal(err)
	}
	if _, err := resources.LoadSnapshot("different", res); err == nil {
		t.Fatal("instruction mismatch accepted")
	}
	badNames := res
	badNames.MCPServerNames = []string{"unexpected"}
	if _, err := resources.LoadSnapshot("prompt", badNames); err == nil {
		t.Fatal("server name mismatch accepted")
	}
	put(t, filepath.Join(rules, "rule"), "tampered")
	if _, err := resources.LoadSnapshot("prompt", res); err == nil {
		t.Fatal("tampered rule accepted")
	}
	paths, err := resources.StageToSession(snapshot, session, workspace, config, resources.StageLayout{RulesDir: "custom/rules"})
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(paths.Dir) != session {
		t.Fatalf("staged outside session: %s", paths.Dir)
	}
	for path, digest := range map[string]string{
		paths.InstructionsFile:                  res.InstructionsDigest,
		filepath.Join(paths.RulesDir, "rule"):   res.RuleDigests["rule"],
		filepath.Join(paths.SkillsDir, "skill"): res.SkillDigests["skill"],
		paths.MCPFile:                           res.MCPDigest,
	} {
		if _, err := resources.VerifyFile(path, digest); err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(path); err != nil || !hostfs.PrivateFile(path, info) {
			t.Fatalf("non-private output %s: %v", path, err)
		}
	}
	for _, boundary := range []string{workspace, config, filepath.Dir(workspace)} {
		if _, err := resources.StageToSession(snapshot, boundary, workspace, config, resources.StageLayout{}); err == nil {
			t.Fatalf("boundary accepted: %s", boundary)
		}
	}
	if _, err := resources.StageToSession(snapshot, session, workspace, config, resources.StageLayout{RulesDir: "../escape"}); err == nil {
		t.Fatal("escaping layout accepted")
	}
	link := filepath.Join(session, "link")
	if err := os.Symlink(instruction, link); err != nil {
		t.Fatal(err)
	}
	if err := resources.WriteStable(link, []byte("overwritten"), 0o600); err == nil {
		t.Fatal("write accepted symlink")
	}
	if _, err := resources.VerifyFile(instruction, res.InstructionsDigest); err != nil {
		t.Fatal(err)
	}
}
