package instance

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/builtins"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/internal/executor/teststub"
)

const (
	skillName = "sample-skill"
	skillText = "---\nname: sample-skill\ndescription: |\n  A sample skill.\n---\n\nFollow this fixture.\n"
	mcpText   = `{"schema_version":1,"servers":{"z-local":{"transport":"stdio","command":"fixture","args":["--port","3000"],"env_vars":["SERVICE_API_KEY"]},"a-http":{"transport":"http","url":"https://mcp.example.invalid/v1","env_vars":["MCP_ACCESS_TOKEN"]}}}`
)

func newTestRegistry(t *testing.T) *registry.Registry {
	t.Helper()
	reg := builtins.NewRegistry()
	if err := reg.Register(teststub.Registration()); err != nil {
		t.Fatal(err)
	}
	return reg
}

func TestProductionRegistryRejectsUnregisteredExecutors(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "instances"), builtins.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"codex", "daphnis", teststub.Name} {
		err := store.Create(Definition{Name: name, Executor: name}, CreateOptions{})
		if err == nil || !strings.Contains(err.Error(), "unknown instance executor") {
			t.Errorf("Create with executor %q returned %v", name, err)
		}
	}
	checkAbsent(t, store.Dir())
}

func newStore(t *testing.T) *Store {
	t.Helper()
	store, err := New(filepath.Join(t.TempDir(), "instances"), newTestRegistry(t))
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func privateDir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
}

func writeFile(t *testing.T, file, data string) {
	t.Helper()
	if err := os.WriteFile(file, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func checkMode(t *testing.T, file string, mode fs.FileMode) {
	t.Helper()
	info, err := os.Lstat(file)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode() != mode {
		t.Fatalf("%s mode = %v, want %v", file, info.Mode(), mode)
	}
}

func checkAbsent(t *testing.T, name string) {
	t.Helper()
	if _, err := os.Lstat(name); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%s should be absent, got %v", name, err)
	}
}

func makeSkillSource(t *testing.T) (string, map[string]string) {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		skillName + "/SKILL.md":           skillText + strings.Repeat("additional instruction\n", 5000),
		skillName + "/references/info.md": "# Reference\n",
	}
	for file, contents := range files {
		file = filepath.Join(dir, file)
		privateDir(t, filepath.Dir(file))
		writeFile(t, file, contents)
	}
	return dir, files
}

func TestCreateAtomicAndInspectReadOnly(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	const secret = "private-auth-material-fixture"
	t.Setenv("BUILDER_AUTH_TOKEN", secret)

	store, err := New("", newTestRegistry(t))
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(home, ".csm", "instances"); store.Dir() != want {
		t.Fatalf("default instance directory = %s, want %s", store.Dir(), want)
	}
	if items, err := store.List(); err != nil || len(items) != 0 {
		t.Fatalf("listing a missing store = %v, %v", items, err)
	}
	checkAbsent(t, filepath.Join(home, ".csm"))

	source, _ := makeSkillSource(t)
	decl := filepath.Join(t.TempDir(), "declaration.json")
	writeFile(t, decl, mcpText)
	def := Definition{
		Name: "dev", Executor: teststub.Name, Description: "Isolated development Builder",
		Policy:         Policy{Model: "test-model", Effort: "medium", SandboxMode: "workspace-write", RequireNativeSandbox: true},
		Auth:           registry.AuthSelector{Mode: registry.AuthEnvVar, EnvVar: "BUILDER_AUTH_TOKEN"},
		ExecutorConfig: json.RawMessage(`{"preflight_enabled":true,"proxy":{"https_proxy":"http://proxy.invalid"}}`),
		Resources:      Resources{SkillsEnabled: true},
	}
	if err := store.Create(def, CreateOptions{SkillsDir: source, MCPFile: decl}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(store.Dir(), def.Name)
	for _, path := range []string{filepath.Dir(store.Dir()), store.Dir(), dir, filepath.Join(dir, "skills", skillName, "references")} {
		checkMode(t, path, os.ModeDir|0o700)
	}
	for _, path := range []string{configFileName, mcpFileName, "skills/" + skillName + "/SKILL.md"} {
		checkMode(t, filepath.Join(dir, path), 0o600)
	}
	config := filepath.Join(dir, configFileName)
	before, err := os.ReadFile(config)
	if err != nil || strings.Contains(string(before), secret) {
		t.Fatalf("unexpected persisted config: %v", err)
	}
	if err := store.Create(def, CreateOptions{}); !errors.Is(err, ErrInstanceExists) {
		t.Fatalf("duplicate creation = %v", err)
	}
	result, err := store.Inspect(def.Name)
	if err != nil {
		t.Fatal(err)
	}
	if result.PolicyError != "" || result.SchemaVersion != SchemaVersion || result.Executor != def.Executor ||
		result.Policy.Model != def.Policy.Model || !result.MCPRuntimeSupported || !result.MCP.Declared ||
		!slices.Equal(result.MCP.ServerNames, []string{"a-http", "z-local"}) || len(result.Skills) != 1 ||
		result.Skills[0].Name != skillName || !result.AuthPrerequisites.EnvAPIKeySet ||
		result.LiveAuthVerified || result.AuthPrerequisites.LiveAuthVerified ||
		!strings.Contains(string(result.EffectiveConfig), "http://proxy.invalid") {
		t.Fatalf("unexpected inspection: %+v", result)
	}
	if encoded, err := json.Marshal(result); err != nil || strings.Contains(string(encoded), secret) ||
		strings.Contains(string(encoded), "mcp.example.invalid") {
		t.Fatalf("inspection exposes credential or MCP server config, or failed to encode: %v", err)
	}
	if after, err := os.ReadFile(config); err != nil || string(after) != string(before) {
		t.Fatalf("config changed during duplicate creation or inspection: %v", err)
	}
	if entries, err := os.ReadDir(store.Dir()); err != nil || len(entries) != 1 || entries[0].Name() != "dev" {
		t.Fatalf("unexpected publication entries: %v (%v)", entries, err)
	}
}

func TestConcurrentCreateDoesNotOverwrite(t *testing.T) {
	store := newStore(t)
	const count = 12
	var all sync.WaitGroup
	results := make(chan error, count)
	for index := range count {
		all.Go(func() {
			results <- store.Create(Definition{
				Name: "same", Executor: "fake", Description: fmt.Sprintf("writer-%d", index),
			}, CreateOptions{})
		})
	}
	all.Wait()
	close(results)
	var successes int
	for err := range results {
		if err == nil {
			successes++
		} else if !errors.Is(err, ErrInstanceExists) {
			t.Fatal(err)
		}
	}
	result, err := store.Inspect("same")
	if err != nil || successes != 1 || !strings.HasPrefix(result.Description, "writer-") {
		t.Fatalf("expected one complete publication, got %d, %v, %v", successes, result, err)
	}
	empty := filepath.Join(store.Dir(), "empty")
	privateDir(t, empty)
	if err := store.Create(Definition{Name: "empty", Executor: "fake"}, CreateOptions{}); !errors.Is(err, ErrInstanceExists) {
		t.Fatalf("pre-existing empty directory was accepted: %v", err)
	}
	checkAbsent(t, filepath.Join(empty, configFileName))
}

func TestRejectUnsafeDefinitions(t *testing.T) {
	store := newStore(t)
	for _, tc := range []struct {
		name  string
		alter func(*Definition)
		want  string
	}{
		{"traversal", func(d *Definition) { d.Name = "../out" }, "safe direct-child"},
		{"hidden", func(d *Definition) { d.Name = ".system" }, "safe direct-child"},
		{"unknown executor", func(d *Definition) { d.Executor = "invalid" }, "unknown instance executor"},
		{"unknown config key", func(d *Definition) { d.ExecutorConfig = json.RawMessage(`{"token":"secret"}`) }, "invalid stub executor configuration"},
		{"legacy schema", func(d *Definition) { d.SchemaVersion = 1 }, "unsupported instance schema version"},
		{"sandbox override", func(d *Definition) { d.Policy.SandboxMode = "danger-full-access" }, "sandbox mode"},
		{"network override", func(d *Definition) { d.Policy.NetworkAccess = true }, "network isolation"},
		{"approval override", func(d *Definition) { d.Policy.ApprovalMode = "on-request" }, "approval mode"},
		{"timeout overflow", func(d *Definition) { d.Policy.IdleTimeoutMs = 1 << 62 }, "idle timeout"},
		{"unknown auth selector", func(d *Definition) { d.Auth.EnvVar = "TOKEN=secret" }, "environment variable"},
		{"credential URL", func(d *Definition) { d.Auth.AuthSource = "https://secret@auth.invalid" }, "local file path"},
		{"MCP enabled", func(d *Definition) { d.Resources.MCPEnabled = true }, "requires an mcp.json declaration"},
		{"skills unsupported", func(d *Definition) { d.Executor = "fake"; d.Resources.SkillsEnabled = true }, "managed skills"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			def := Definition{Name: "dev", Executor: teststub.Name}
			tc.alter(&def)
			err := store.Create(def, CreateOptions{})
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "secret") {
				t.Fatalf("unsafe configuration accepted or misreported: %v", err)
			}
			checkAbsent(t, store.Dir())
		})
	}
}

func TestLegacyInstanceDefinitionFailsClosed(t *testing.T) {
	store := newStore(t)
	const name = "legacy"
	const legacy = `{"schema_version":1,"name":"legacy","executor":"fake","roles":["builder"],"policy":{},"auth":{},"executor_config":{},"resources":{}}`
	dir := filepath.Join(store.Dir(), name)
	privateDir(t, dir)
	file := filepath.Join(dir, configFileName)
	writeFile(t, file, legacy)
	if _, err := store.Inspect(name); !errors.Is(err, errSchemaVersion) {
		t.Fatalf("Inspect returned %v for a schema 1 definition", err)
	}
	if opened, err := store.Open(name); !errors.Is(err, errSchemaVersion) {
		if opened != nil {
			opened.Close()
		}
		t.Fatalf("Open returned %v for a schema 1 definition", err)
	}
	items, err := store.List()
	if err != nil || len(items) != 1 || items[0].Name != name || items[0].Valid || items[0].Error != errSchemaVersion.Error() {
		t.Fatalf("List = %+v, %v", items, err)
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != legacy {
		t.Fatalf("legacy instance definition changed: %v", err)
	}

	writeFile(t, file, strings.Replace(legacy, `"schema_version":1`, `"schema_version":2`, 1))
	if _, err := store.Inspect(name); !errors.Is(err, errSchemaVersion) {
		t.Fatalf("Inspect returned %v for a schema 2 definition with a roles field", err)
	}
}

func TestMCPStrictSchema(t *testing.T) {
	if parsed, err := DecodeMCP([]byte(mcpText)); err != nil || len(parsed.Servers) != 2 {
		t.Fatalf("valid MCP declaration rejected: %v (%v)", parsed, err)
	}
	for _, tc := range []string{
		`{"schema_version":0,"servers":{}}`,
		`{"schema_version":1,"servers":null}`,
		`{"schema_version":1,"servers":{"../unsafe":{"transport":"stdio","command":"fixture"}}}`,
		`{"schema_version":1,"servers":{"s":{"transport":"stdio"}}}`,
		`{"schema_version":1,"servers":{"s":{"transport":"stdio","command":"fixture","url":"https://example.invalid"}}}`,
		`{"schema_version":1,"servers":{"s":{"transport":"http","url":"https://u:secret@example.invalid"}}}`,
		`{"schema_version":1,"servers":{"s":{"transport":"http","url":"https://example.invalid?access_token=secret"}}}`,
		`{"schema_version":1,"servers":{"s":{"transport":"http","url":"file:///tmp/mcp"}}}`,
		`{"schema_version":1,"servers":{"s":{"transport":"sse","url":"https://example.invalid"}}}`,
		`{"schema_version":1,"servers":{"s":{"transport":"stdio","command":"fixture","env":{"TOKEN":"secret"}}}}`,
		`{"schema_version":1,"servers":{"s":{"transport":"http","url":"https://example.invalid","headers":{"Authorization":"secret"}}}}`,
		`{"schema_version":1,"servers":{"s":{"transport":"stdio","command":"fixture","token":"secret"}}}`,
		`{"schema_version":1,"servers":{"s":{"transport":"stdio","command":"fixture","api_key":"secret"}}}`,
		`{"schema_version":1,"servers":{"s":{"transport":"stdio","command":"fixture","password":"secret"}}}`,
		`{"schema_version":1,"servers":{"s":{"transport":"stdio","command":"fixture","args":["--api-key","secret"]}}}`,
		`{"schema_version":1,"servers":{"s":{"transport":"stdio","command":"TOKEN=secret"}}}`,
		`{"schema_version":1,"servers":{"s":{"transport":"stdio","command":"fixture","args":["TOKEN=secret"]}}}`,
		`{"schema_version":1,"servers":{"s":{"transport":"stdio","command":"fixture","env_vars":["TOKEN=secret"]}}}`,
		`{"schema_version":1,"servers":{"s":{"transport":"stdio","command":"fixture","env_vars":["TOKEN","TOKEN"]}}}`,
		`{"schema_version":1,"servers":{"s":{"transport":"stdio","command":"fixture","Command":"secret"}}}`,
		`{"schema_version":1,"servers":{},"servers":{}}`,
	} {
		_, err := DecodeMCP([]byte(tc))
		if err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("invalid MCP declaration accepted or its credentials exposed: %v, input %s", err, tc)
		}
	}
}

func TestEditedMCPEnabledFailsClosed(t *testing.T) {
	store := newStore(t)
	decl := filepath.Join(t.TempDir(), "mcp.json")
	writeFile(t, decl, mcpText)
	if err := store.Create(Definition{Name: "dev", Executor: "fake"}, CreateOptions{MCPFile: decl}); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(store.Dir(), "dev", configFileName)
	data, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, config, strings.Replace(string(data), `"mcp_enabled": false`, `"mcp_enabled": true`, 1))
	inspection, err := store.Inspect("dev")
	if err != nil || !inspection.MCP.Declared || inspection.MCPRuntimeSupported || !strings.Contains(inspection.PolicyError, "managed MCP") {
		t.Fatalf("unsupported MCP missing from inspection: %+v (%v)", inspection, err)
	}
	loaded, err := store.Open("dev")
	if loaded != nil {
		loaded.Close()
	}
	var failure *executor.ExecutionError
	if !errors.As(err, &failure) || failure.Kind != executor.FailurePolicyUnsupported {
		t.Fatalf("MCP runtime request was accepted: %v", err)
	}
}

func TestUnsafeSkillsAreRejectedBeforePublication(t *testing.T) {
	const file = "example/SKILL.md"
	for _, tc := range []struct {
		name  string
		build func(*testing.T, string)
	}{
		{"missing", func(t *testing.T, dir string) {}},
		{"empty", func(t *testing.T, dir string) { writeFile(t, filepath.Join(dir, file), "") }},
		{"no frontmatter", func(t *testing.T, dir string) { writeFile(t, filepath.Join(dir, file), "# Skill") }},
		{"empty frontmatter", func(t *testing.T, dir string) { writeFile(t, filepath.Join(dir, file), "---\n---\n") }},
		{"invalid frontmatter", func(t *testing.T, dir string) { writeFile(t, filepath.Join(dir, file), "---\nname: [\n---\n") }},
		{"symlink", func(t *testing.T, dir string) {
			target := filepath.Join(dir, "example", "support.md")
			writeFile(t, target, skillText)
			if err := os.Symlink("support.md", filepath.Join(dir, file)); err != nil {
				t.Fatal(err)
			}
		}},
		{"hard link", func(t *testing.T, dir string) {
			original := filepath.Join(dir, file)
			writeFile(t, original, skillText)
			if err := os.Link(original, filepath.Join(t.TempDir(), "linked")); err != nil {
				t.Fatal(err)
			}
		}},
		{"hidden system", func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, file), skillText)
			privateDir(t, filepath.Join(dir, ".system"))
		}},
		{"hidden supporting file", func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, file), skillText)
			writeFile(t, filepath.Join(dir, "example", ".secret"), "hidden")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newStore(t)
			source := t.TempDir()
			privateDir(t, filepath.Join(source, "example"))
			tc.build(t, source)
			err := store.Create(Definition{Name: "invalid", Executor: teststub.Name, Resources: Resources{SkillsEnabled: true}}, CreateOptions{SkillsDir: source})
			if err == nil {
				t.Fatal("unsafe skill source accepted")
			}
			if entries, err := os.ReadDir(store.Dir()); err != nil || len(entries) != 0 {
				t.Fatalf("failed create left a partial publication: %v (%v)", entries, err)
			}
		})
	}
}

func TestSnapshotToRunIsIndependentAndVerifiesContents(t *testing.T) {
	store := newStore(t)
	source, files := makeSkillSource(t)
	decl := filepath.Join(t.TempDir(), "mcp.json")
	writeFile(t, decl, mcpText)
	def := Definition{Name: "dev", Executor: teststub.Name, Resources: Resources{SkillsEnabled: true}}
	if err := store.Create(def, CreateOptions{SkillsDir: source, MCPFile: decl}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "executors", "dev", "config")
	privateDir(t, dir)
	snapshot, err := store.SnapshotToRun("dev", dir)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.SkillsDir != filepath.Join(dir, skillsDirectory) ||
		snapshot.MCPDigest != fmt.Sprintf("%x", sha256.Sum256([]byte(mcpText))) ||
		!slices.Equal(snapshot.MCPServerNames, []string{"a-http", "z-local"}) || snapshot.MCPEnabled ||
		len(snapshot.SkillDigests) != len(files) {
		t.Fatalf("unexpected snapshot: %+v", snapshot)
	}
	for name, data := range files {
		path := filepath.Join(snapshot.SkillsDir, name)
		if digest := fmt.Sprintf("%x", sha256.Sum256([]byte(data))); snapshot.SkillDigests[name] != digest {
			t.Errorf("digest for %s = %s, want %s", name, snapshot.SkillDigests[name], digest)
		}
		checkMode(t, filepath.Dir(path), os.ModeDir|0o700)
		checkMode(t, path, 0o600)
	}
	checkMode(t, filepath.Join(dir, mcpFileName), 0o600)
	if _, err := store.SnapshotToRun("dev", dir); err == nil {
		t.Fatal("an existing snapshot could be overwritten")
	}
	if err := store.Remove("dev", noActiveRun); err != nil {
		t.Fatal(err)
	}
	if err := VerifySnapshot(dir, snapshot); err != nil {
		t.Fatalf("verification depended on the global instance: %v", err)
	}
	file := filepath.Join(snapshot.SkillsDir, skillName, "SKILL.md")
	writeFile(t, file, skillText+"changed")
	if err := VerifySnapshot(dir, snapshot); err == nil || !strings.Contains(err.Error(), "digest mismatch") {
		t.Fatalf("tampered skill snapshot accepted: %v", err)
	}
	writeFile(t, file, files[skillName+"/SKILL.md"])
	extra := filepath.Join(snapshot.SkillsDir, skillName, "extra.txt")
	writeFile(t, extra, "extra")
	if err := VerifySnapshot(dir, snapshot); err == nil {
		t.Fatal("additional file accepted in snapshot")
	}
	if err := os.Remove(extra); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(snapshot.SkillsDir, skillName, "extra")
	privateDir(t, empty)
	if err := VerifySnapshot(dir, snapshot); err == nil {
		t.Fatal("additional directory accepted in snapshot")
	}
	if err := os.Remove(empty); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, mcpFileName), mcpText+"\n")
	if err := VerifySnapshot(dir, snapshot); err == nil || !strings.Contains(err.Error(), "MCP snapshot") {
		t.Fatalf("tampered MCP snapshot accepted: %v", err)
	}
	writeFile(t, filepath.Join(dir, mcpFileName), mcpText)
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := VerifySnapshot(dir, snapshot); err == nil {
		t.Fatal("missing skill snapshot file was accepted")
	}
}

func noActiveRun(string) (string, bool) { return "", false }

func TestListResilientAndRemovePathSafe(t *testing.T) {
	store := newStore(t)
	if err := store.Create(Definition{Name: "healthy", Executor: "fake"}, CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(store.Dir(), "broken")
	privateDir(t, broken)
	writeFile(t, filepath.Join(broken, configFileName), `{"token":"secret"}`)
	outside := t.TempDir()
	sentinel := filepath.Join(outside, "sentinel")
	writeFile(t, sentinel, "untouched")
	link := filepath.Join(store.Dir(), "linked")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	linkedConfig := filepath.Join(store.Dir(), "linked-config")
	privateDir(t, linkedConfig)
	writeFile(t, filepath.Join(linkedConfig, "target.json"), `{"schema_version":1}`)
	if err := os.Symlink("target.json", filepath.Join(linkedConfig, configFileName)); err != nil {
		t.Fatal(err)
	}

	items, err := store.List()
	if err != nil || len(items) != 4 || items[0].Valid || items[0].Error == "" || !items[1].Valid ||
		items[1].Name != "healthy" || items[2].Valid || items[3].Valid {
		t.Fatalf("listing did not isolate broken entries: %+v (%v)", items, err)
	}
	for _, name := range []string{"linked", "../outside"} {
		if err := store.Remove(name, noActiveRun); err == nil {
			t.Fatalf("unsafe instance removal accepted for %s", name)
		}
	}
	if info, err := os.Lstat(link); err != nil || info.Mode()&fs.ModeSymlink == 0 {
		t.Fatalf("instance symlink was changed: %v (%v)", info, err)
	}
	if data, err := os.ReadFile(sentinel); err != nil || string(data) != "untouched" {
		t.Fatalf("external file changed: %q (%v)", data, err)
	}
	if err := store.Remove("broken", noActiveRun); err != nil {
		t.Fatalf("could not remove corrupt direct child: %v", err)
	}
	checkAbsent(t, broken)
	runs := filepath.Join(store.Dir(), "runs")
	privateDir(t, runs)
	if err := store.Remove("runs", noActiveRun); err == nil {
		t.Fatal("removal accepted a directory without an instance definition")
	}
	checkMode(t, runs, os.ModeDir|0o700)
}

func TestRemoveChecksActiveLockedRunAndPreservesHistory(t *testing.T) {
	store := newStore(t)
	if err := store.Create(Definition{Name: "dev", Executor: "fake"}, CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "runs", "active-run")
	privateDir(t, dir)
	history := filepath.Join(dir, "run.json")
	writeFile(t, history, "historical record")
	lockPath := filepath.Join(dir, "run.lock")
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	active := func(name string) (string, bool) {
		if name != "dev" {
			t.Fatalf("active lookup called for %q", name)
		}
		f, err := os.Open(lockPath)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		switch {
		case err == nil:
			return "", false
		case errors.Is(err, syscall.EWOULDBLOCK):
			return "active-run", true
		default:
			t.Fatal(err)
			return "", false
		}
	}
	if err := store.Remove("dev", active); err == nil {
		t.Fatal("active instance removal accepted")
	} else {
		var inUse *ErrInstanceInUse
		if !errors.As(err, &inUse) || inUse.RunID != "active-run" {
			t.Fatalf("unexpected active lock error: %v", err)
		}
	}
	if _, err := store.Inspect("dev"); err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.Remove("dev", active); err != nil {
		t.Fatal(err)
	}
	checkAbsent(t, filepath.Join(store.Dir(), "dev"))
	if got, err := os.ReadFile(history); err != nil || string(got) != "historical record" {
		t.Fatalf("historical run changed or deleted: %q (%v)", got, err)
	}
}

func TestOpenedInstanceHoldsSharedStoreLock(t *testing.T) {
	store := newStore(t)
	if err := store.Create(Definition{Name: "dev", Executor: "fake"}, CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	active, err := store.Open("dev")
	if err != nil {
		t.Fatal(err)
	}
	defer active.Close()
	dir, err := os.Open(store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("opened instance did not block exclusive store lock: %v", err)
	}
	if err := active.Close(); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("closing instance did not release shared store lock: %v", err)
	}
}

func TestRunAssemblyProvenanceAndSnapshotIntegrity(t *testing.T) {
	store := newStore(t)
	baseSkills, _ := makeSkillSource(t)
	baseMCP := filepath.Join(t.TempDir(), "base.json")
	writeFile(t, baseMCP, mcpText)
	auth := registry.AuthSelector{Mode: registry.AuthEnvVar, EnvVar: "BUILDER_TOKEN"}
	def := Definition{Name: "dev", Executor: teststub.Name, Auth: auth, Resources: Resources{SkillsEnabled: true, MCPEnabled: true}}
	if err := store.Create(def, CreateOptions{SystemInstruction: "base instruction", SkillsDir: baseSkills, MCPFile: baseMCP}); err != nil {
		t.Fatal(err)
	}
	checkMode(t, filepath.Join(store.Dir(), "dev", promptFileName), 0o600)
	opened, err := store.Open("dev")
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()

	runSkills, _ := makeSkillSource(t)
	if err := os.Rename(filepath.Join(runSkills, skillName), filepath.Join(runSkills, "run-skill")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(runSkills, "run-skill", skillDocument), strings.ReplaceAll(skillText, skillName, "run-skill"))
	rules := t.TempDir()
	privateDir(t, filepath.Join(rules, "team"))
	writeFile(t, filepath.Join(rules, "team", "build.md"), "Run the checked tests.")
	runMCP := filepath.Join(t.TempDir(), "run.json")
	writeFile(t, runMCP, `{"schema_version":1,"servers":{"run-only":{"transport":"stdio","command":"fixture"}}}`)
	input := RunAssemblyInput{Instructions: "run instruction", RulesDir: rules, SkillsDir: runSkills, MCPFile: runMCP}
	reg := teststub.Registration()
	dir := filepath.Join(t.TempDir(), "executors", "dev", "config")
	privateDir(t, dir)
	snapshot, err := AssembleRun(dir, opened, input, reg, auth)
	if err != nil {
		t.Fatal(err)
	}
	if !snapshot.MCPEnabled || len(snapshot.MCPServerNames) != 3 || len(snapshot.RuleDigests) != 1 || len(snapshot.SkillDigests) != 4 {
		t.Fatalf("incomplete merged resources: %+v", snapshot)
	}
	if text, err := ReadSnapshotInstruction(dir, snapshot); err != nil || text != "base instruction\n\nrun instruction" {
		t.Fatalf("snapshot instructions = %q, %v", text, err)
	}
	for _, name := range []string{instructionsFileName, assemblyFileName, mcpFileName, "rules/team/build.md"} {
		checkMode(t, filepath.Join(dir, name), 0o600)
	}
	manifestData, err := os.ReadFile(filepath.Join(dir, assemblyFileName))
	var manifest assemblyManifest
	if err != nil || json.Unmarshal(manifestData, &manifest) != nil || manifest.Instance != "dev" ||
		!slices.Equal(manifest.Files[instructionsFileName].Layers, []string{"instance", "run"}) ||
		!slices.Equal(manifest.Files["rules/team/build.md"].Layers, []string{"run"}) ||
		!slices.Equal(manifest.Files["skills/sample-skill/SKILL.md"].Layers, []string{"instance"}) ||
		manifest.MCPServers["run-only"] != "run" || manifest.MCPServers["z-local"] != "instance" {
		t.Fatalf("missing assembly provenance: %s %v", manifestData, err)
	}
	other := filepath.Join(t.TempDir(), "config")
	privateDir(t, other)
	again, err := AssembleRun(other, opened, input, reg, auth)
	if err != nil || again.AssemblyDigest != snapshot.AssemblyDigest {
		t.Fatalf("assembly varied by destination: %+v, %v", again, err)
	}
	if err := opened.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.Remove("dev", noActiveRun); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(rules, "team", "build.md"), "Changed host rules after assembly.")
	writeFile(t, runMCP, "changed host MCP")
	if err := VerifySnapshot(dir, snapshot); err != nil {
		t.Fatalf("snapshot depended on mutable sources: %v", err)
	}
	for _, file := range []string{assemblyFileName, instructionsFileName, "rules/team/build.md"} {
		path := filepath.Join(dir, file)
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, path, "tampered")
		if err := VerifySnapshot(dir, snapshot); err == nil {
			t.Fatalf("accepted tampered %s", file)
		}
		writeFile(t, path, string(before))
	}
	writeFile(t, filepath.Join(dir, "unexpected.md"), "extra")
	if err := VerifySnapshot(dir, snapshot); err == nil {
		t.Fatal("unexpected root file accepted")
	}
}

func TestRunAssemblyRejectsConflictsAndUnsafeInputs(t *testing.T) {
	store := newStore(t)
	skills, _ := makeSkillSource(t)
	mcp := filepath.Join(t.TempDir(), "mcp.json")
	writeFile(t, mcp, mcpText)
	reg := teststub.Registration()
	auth := registry.AuthSelector{Mode: registry.AuthEnvVar, EnvVar: "BUILDER_TOKEN"}
	if err := store.Create(Definition{Name: "dev", Executor: reg.Name, Auth: auth, Resources: Resources{SkillsEnabled: true, MCPEnabled: true}},
		CreateOptions{SkillsDir: skills, MCPFile: mcp}); err != nil {
		t.Fatal(err)
	}
	opened, err := store.Open("dev")
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	for _, input := range []RunAssemblyInput{{SkillsDir: skills}, {MCPFile: mcp}} {
		dir := filepath.Join(t.TempDir(), "config")
		privateDir(t, dir)
		if _, err := AssembleRun(dir, opened, input, reg, auth); !errors.Is(err, ErrResourceConflict) {
			t.Fatalf("expected duplicate resource rejection: %v", err)
		} else {
			var coded interface{ ErrorCode() string }
			if !errors.As(err, &coded) || coded.ErrorCode() != "resource_conflict" {
				t.Fatalf("duplicate resource error has no code: %v", err)
			}
		}
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
			t.Fatalf("partial snapshot published: %v, %v", entries, err)
		}
	}
	for _, name := range []string{"PATH", "STUB_HOME", auth.EnvVar} {
		dir := filepath.Join(t.TempDir(), "config")
		privateDir(t, dir)
		bad := filepath.Join(t.TempDir(), "mcp.json")
		writeFile(t, bad, strings.Replace(mcpText, "SERVICE_API_KEY", name, 1))
		if _, err := AssembleRun(dir, nil, RunAssemblyInput{MCPFile: bad}, reg, auth); err == nil {
			t.Fatalf("accepted reserved MCP variable %q", name)
		}
	}
	for _, name := range []string{".hidden.md", "setup.sh", "oversize.txt", "linked.md", "hard.md"} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "config")
			privateDir(t, dir)
			rules := t.TempDir()
			target := filepath.Join(t.TempDir(), "source.md")
			writeFile(t, target, "external rule")
			path := filepath.Join(rules, name)
			switch name {
			case "linked.md":
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			case "hard.md":
				if err := os.Link(target, path); err != nil {
					t.Fatal(err)
				}
			case "oversize.txt":
				writeFile(t, path, strings.Repeat("x", maxRuleBytes+1))
			default:
				writeFile(t, path, "rule")
			}
			if _, err := AssembleRun(dir, nil, RunAssemblyInput{RulesDir: rules}, reg, auth); err == nil {
				t.Fatal("unsafe rule accepted")
			}
		})
	}
}

func TestInstancePromptAndAuthValidatedOnEveryEntryPoint(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	store := newStore(t)
	def := Definition{Name: "dev", Executor: teststub.Name, Auth: registry.AuthSelector{Mode: registry.AuthIsolatedLogin}}
	if err := store.Create(def, CreateOptions{SystemInstruction: "fixture prompt"}); err != nil {
		t.Fatal(err)
	}
	inspection, err := store.Inspect("dev")
	if err != nil || inspection.Auth.AuthHome != filepath.Join(home, ".csm", "auth", def.Executor) || !inspection.Resources.PromptEnabled {
		t.Fatalf("prompt and isolated auth were not saved: %+v, %v", inspection, err)
	}
	dir := filepath.Join(store.Dir(), "dev")
	config := filepath.Join(dir, configFileName)
	prompt := filepath.Join(dir, promptFileName)
	original, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	for _, edit := range []func(){
		func() { writeFile(t, config, strings.ReplaceAll(string(original), inspection.Auth.AuthHome, home)) },
		func() { writeFile(t, prompt, strings.Repeat("a", maxInstructionBytes+1)) },
		func() {
			if err := os.Chmod(prompt, 0o644); err != nil {
				t.Fatal(err)
			}
		},
	} {
		edit()
		if list, err := store.List(); err != nil || len(list) != 1 || list[0].Valid {
			t.Fatalf("List accepted unsafe instance: %+v, %v", list, err)
		}
		if _, err := store.Inspect("dev"); err == nil {
			t.Fatal("Inspect accepted unsafe instance")
		}
		if opened, err := store.Open("dev"); err == nil {
			opened.Close()
			t.Fatal("Open accepted unsafe instance")
		}
		writeFile(t, config, string(original))
		writeFile(t, prompt, "fixture prompt")
		if err := os.Chmod(prompt, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Create(Definition{Name: "unsupported", Executor: "fake"}, CreateOptions{SystemInstruction: "prompt"}); err == nil {
		t.Fatal("instance accepted an unsupported system instruction")
	}
	promptLink := filepath.Join(dir, "linked.md")
	if err := os.Symlink(prompt, promptLink); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSystemInstruction("", promptLink); err == nil {
		t.Fatal("instruction file followed a symlink")
	}
	if err := os.Link(prompt, filepath.Join(dir, "hard.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSystemInstruction("", prompt); err == nil {
		t.Fatal("instruction file accepted a hard link")
	}
}

func TestTaskSkillSelectionAndPresetUpdate(t *testing.T) {
	store := newStore(t)
	auth := registry.AuthSelector{Mode: registry.AuthEnvVar, EnvVar: "BUILDER_TOKEN"}
	if err := store.Create(Definition{Name: "shared", Executor: teststub.Name, Auth: auth}, CreateOptions{SystemInstruction: "persistent"}); err != nil {
		t.Fatal(err)
	}
	skills, _ := makeSkillSource(t)
	privateDir(t, filepath.Join(skills, "unrelated"))
	writeFile(t, filepath.Join(skills, "unrelated", skillDocument), strings.ReplaceAll(skillText, skillName, "unrelated"))
	base, err := store.Open("shared")
	if err != nil {
		t.Fatal(err)
	}
	reg := teststub.Registration()
	selected := RunAssemblyInput{SkillsDir: skills, Skills: []string{skillName}}
	dir := filepath.Join(t.TempDir(), "selected")
	privateDir(t, dir)
	snapshot, err := AssembleRun(dir, base, selected, reg, auth)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.SkillDigests[skillName+"/SKILL.md"] == "" {
		t.Fatal("selected skill missing")
	}
	checkAbsent(t, filepath.Join(snapshot.SkillsDir, "unrelated"))
	other, err := PreviewRun(base, RunAssemblyInput{}, reg, auth)
	if err != nil || other.SkillsDir != "" {
		t.Fatalf("temporary skill leaked: %v", err)
	}
	selected.Skills = []string{"missing"}
	if _, err = PreviewRun(base, selected, reg, auth); err == nil {
		t.Fatal("missing skill accepted")
	}
	if err = base.Close(); err != nil {
		t.Fatal(err)
	}
	if err = store.Update("shared", func(p *Policy, d *string) error { *d = "changed"; return nil }); err != nil {
		t.Fatal(err)
	}
	if err = VerifySnapshot(dir, snapshot); err != nil {
		t.Fatal(err)
	}
	next, err := store.Open("shared")
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	after, err := PreviewRun(next, RunAssemblyInput{}, reg, auth)
	if err != nil || after.AssemblyDigest != other.AssemblyDigest || next.Definition().Description != "changed" {
		t.Fatal("unexpected resource change")
	}
}

func TestPreviewMergedMCPTransports(t *testing.T) {
	store := newStore(t)
	auth := registry.AuthSelector{Mode: registry.AuthEnvVar, EnvVar: "BUILDER_TOKEN"}
	dir := t.TempDir()
	baseFile, runFile := filepath.Join(dir, "base.json"), filepath.Join(dir, "run.json")
	writeFile(t, baseFile, mcpText)
	writeFile(t, runFile, `{"schema_version":1,"servers":{"run":{"transport":"stdio","command":"local"}}}`)
	for _, enabled := range []bool{true, false} {
		name := fmt.Sprintf("preset-%t", enabled)
		def := Definition{Name: name, Executor: teststub.Name, Auth: auth, Resources: Resources{MCPEnabled: enabled}}
		if err := store.Create(def, CreateOptions{MCPFile: baseFile}); err != nil {
			t.Fatal(err)
		}
		base, err := store.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range []string{"", runFile} {
			preview, err := PreviewRun(base, RunAssemblyInput{MCPFile: file}, teststub.Registration(), auth)
			if err != nil {
				t.Fatal(err)
			}
			var want []string
			if enabled {
				want = []string{"http", "stdio"}
			} else if file != "" {
				want = []string{"stdio"}
			}
			if !slices.Equal(preview.MCPTransports, want) {
				t.Errorf("enabled=%t run=%t transports=%v want %v", enabled, file != "", preview.MCPTransports, want)
			}
			data, err := json.Marshal(preview)
			if err != nil || strings.Contains(string(data), "MCPTransports") || strings.Contains(string(data), "stdio") {
				t.Fatalf("transient transport evidence leaked: %s %v", data, err)
			}
		}
		if err := base.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
