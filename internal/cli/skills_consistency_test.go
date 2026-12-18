package cli

// This suite validates alignment between Skills/docs and live CLI/SDK interfaces,
// plus installed Skill self-containment. It does not guarantee model compliance
// with prose instructions; runtime gates are enforced by the Core CLI and SDK.
import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/GilbertXD/CSM/internal/executor/audit"
	"github.com/GilbertXD/CSM/internal/executor/pluginhost"
	"github.com/GilbertXD/CSM/internal/executor/registry"
)

func TestInstalledSkillsAreSelfContainedAndListedInREADME(t *testing.T) {
	root := filepath.Clean(filepath.Join("..", ".."))
	readme, err := os.ReadFile(filepath.Join(root, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	skillInstall := regexp.MustCompile(`skills/[^\s"\\]+\.(?:md|py)`)
	listed := map[string]bool{}
	for _, path := range skillInstall.FindAllString(string(readme), -1) {
		listed[path] = true
	}
	if !listed["skills/csm-expand/references/sdk-and-research-guide.md"] || !listed["skills/csm-maintain/references/diagnosis-playbook.md"] {
		t.Fatalf("README install block omits current references")
	}
	installBlock := false
	cleanupLine := ""
	readmeLines := strings.Split(string(readme), "\n")
	cleanupStart, cleanupEnd := -1, -1
	for i, line := range readmeLines {
		if strings.Contains(line, "install -m") || strings.Contains(line, "cp -R") {
			installBlock = true
		}
		if strings.Contains(line, "rm -f") {
			cleanupLine = line
			cleanupStart, cleanupEnd = i, i
		}
		if cleanupStart >= 0 && cleanupEnd == i-1 && strings.HasSuffix(strings.TrimSpace(readmeLines[i-1]), "\\") {
			cleanupEnd = i
		}
		if installBlock && strings.Contains(line, "skills/") && !strings.Contains(line, "rm -f") && cleanupLine == "" {
			for _, obsolete := range []string{"executor-contract.md", "compatibility-checklist.md"} {
				if strings.Contains(line, obsolete) {
					t.Errorf("obsolete file %s appears in install line: %s", obsolete, line)
				}
			}
		}
	}
	if cleanupEnd > cleanupStart {
		cleanupLine = strings.Join(readmeLines[cleanupStart:cleanupEnd+1], " ")
	}
	for _, obsolete := range []string{"executor-contract.md", "compatibility-checklist.md"} {
		if !strings.Contains(cleanupLine, obsolete) {
			t.Fatalf("README cleanup line must remove stale installed reference %s", obsolete)
		}
		for i, line := range readmeLines {
			if strings.Contains(line, obsolete) && (i < cleanupStart || i > cleanupEnd) {
				t.Errorf("obsolete file %s appears outside README cleanup: %s", obsolete, line)
			}
		}
	}

	installed := t.TempDir()
	pluginData, err := os.ReadFile(filepath.Join(root, "plugin.json"))
	if err != nil {
		t.Fatal(err)
	}
	var plugin map[string]any
	if err := json.Unmarshal(pluginData, &plugin); err != nil || plugin["name"] != "csm" {
		t.Fatalf("plugin.json must be valid JSON with name csm: %v", err)
	}
	if err := os.WriteFile(filepath.Join(installed, "plugin.json"), pluginData, 0o600); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(root, "skills"))
	if err != nil {
		t.Fatal(err)
	}
	linkRE := regexp.MustCompile(`\[[^]]*\]\(([^)]+)\)`)
	for _, entry := range entries {
		if !entry.IsDir() || entry.Name() == ".DS_Store" {
			continue
		}
		skillSrc, err := filepath.Abs(filepath.Join(root, "skills", entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(skillSrc, "SKILL.md")); err != nil {
			t.Fatalf("%s has no SKILL.md", entry.Name())
		}
		if !listed[filepath.ToSlash(filepath.Join("skills", entry.Name(), "SKILL.md"))] {
			t.Fatalf("README omits %s", entry.Name())
		}
		linkedReferences := map[string]bool{}
		pendingLinks := map[string][]string{}
		if err := filepath.WalkDir(skillSrc, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || d.Name() == ".DS_Store" {
				return nil
			}
			rel, err := filepath.Rel(skillSrc, path)
			if err != nil {
				return err
			}
			dest := filepath.Join(installed, entry.Name(), rel)
			if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
				return err
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if err := os.WriteFile(dest, data, 0o600); err != nil {
				return err
			}
			if !listed[filepath.ToSlash(filepath.Join("skills", entry.Name(), rel))] {
				return fmt.Errorf("README omits installed file %s", rel)
			}
			if strings.HasSuffix(path, ".md") {
				for _, match := range linkRE.FindAllStringSubmatch(string(data), -1) {
					target := strings.SplitN(match[1], "#", 2)[0]
					if target == "" || strings.HasPrefix(target, "http:") || strings.HasPrefix(target, "https:") {
						continue
					}
					resolved, err := filepath.Abs(filepath.Join(filepath.Dir(dest), filepath.FromSlash(target)))
					if err != nil {
						return err
					}
					installedSkill := filepath.Join(installed, entry.Name())
					if !strings.HasPrefix(resolved, installedSkill+string(os.PathSeparator)) {
						return fmt.Errorf("link escapes skill: %s -> %s", path, target)
					}
					pendingLinks[resolved] = append(pendingLinks[resolved], path+" -> "+target)
					if strings.Contains(filepath.ToSlash(resolved), "/references/") {
						linkedReferences[resolved] = true
					}
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for target, sources := range pendingLinks {
			if _, err := os.Stat(target); err != nil {
				t.Errorf("broken installed skill link %s", strings.Join(sources, ", "))
			}
		}
		refsDir := filepath.Join(installed, entry.Name(), "references")
		if _, err := os.Stat(refsDir); err == nil {
			if err := filepath.WalkDir(refsDir, func(path string, d os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if d.IsDir() {
					return nil
				}
				if !linkedReferences[path] {
					return fmt.Errorf("%s does not link to reference file %s", entry.Name(), path)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		front, err := os.ReadFile(filepath.Join(installed, entry.Name(), "SKILL.md"))
		if err != nil {
			t.Fatal(err)
		}
		want := "---\nname: " + entry.Name() + "\ndescription:"
		if !strings.HasPrefix(string(front), want) || !strings.Contains(string(front), "description: ") {
			t.Fatalf("invalid frontmatter for %s", entry.Name())
		}
	}
}

func TestSkillProtocolConstantsMatchREADME(t *testing.T) {
	root := filepath.Clean(filepath.Join("..", ".."))
	version := exec.Command("go", "run", "./cmd/csm", "version")
	version.Dir = root
	version.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off", "GOSUMDB=off")
	raw, err := version.Output()
	if err != nil {
		t.Fatalf("csm version: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	readme, err := os.ReadFile(filepath.Join(root, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	for key, expected := range map[string]string{"skill_protocol_version": "m01.6", "storage_schema_version": "17", "graph_version": "csm-static-v1", "plugin_protocol_version": "cepp/v2"} {
		if fmt.Sprint(got[key]) != expected {
			t.Errorf("version %s=%v want %s", key, got[key], expected)
		}
		if !strings.Contains(string(readme), expected) {
			t.Errorf("README does not mention %s", expected)
		}
	}
	for _, skill := range []string{"csm", "csm-expand"} {
		data, err := os.ReadFile(filepath.Join(root, "skills", skill, "SKILL.md"))
		if err != nil {
			t.Fatal(err)
		}
		for key, expected := range map[string]string{"skill_protocol_version": "m01.6", "storage_schema_version": "17", "graph_version": "csm-static-v1", "plugin_protocol_version": "cepp/v2"} {
			if key == "plugin_protocol_version" && skill == "csm" {
				continue
			}
			if !strings.Contains(string(data), expected) {
				t.Errorf("%s does not mention %s=%s", skill, key, expected)
			}
		}
	}
}

type skillFlag struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Default  any    `json:"default"`
	Required bool   `json:"required"`
}
type skillCommand struct {
	Name        string         `json:"name"`
	Flags       []skillFlag    `json:"flags"`
	Subcommands []skillCommand `json:"subcommands"`
}

func TestSkillCommandReferencesExistInCLIHelp(t *testing.T) {
	root := filepath.Clean(filepath.Join("..", ".."))
	help := exec.Command("go", "run", "./cmd/csm", "help", "--json")
	help.Dir = root
	help.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off", "GOSUMDB=off")
	raw, err := help.Output()
	if err != nil {
		t.Fatalf("csm help --json: %v", err)
	}
	var helpDoc struct {
		skillCommand
		ConfigSchema map[string]string `json:"config_schema"`
	}
	if err := json.Unmarshal(raw, &helpDoc); err != nil {
		t.Fatal(err)
	}
	find := func(words []string) (*skillCommand, int) {
		cur := &helpDoc.skillCommand
		n := 0
		for n < len(words) {
			var next *skillCommand
			for i := range cur.Subcommands {
				if cur.Subcommands[i].Name == words[n] {
					next = &cur.Subcommands[i]
					break
				}
			}
			if next == nil {
				break
			}
			cur = next
			n++
		}
		return cur, n
	}
	verify, depth := find([]string{"executors", "verify"})
	if depth != 2 || !slices.ContainsFunc(verify.Flags, func(flag skillFlag) bool {
		return flag.Name == "step-timeout" && flag.Type == "duration" && flag.Default == "0s"
	}) {
		t.Error("csm executors verify must expose --step-timeout as a duration with default 0s")
	}
	proxySchema := map[string]string{
		"proxy": "object", "proxy.http_proxy": "string", "proxy.https_proxy": "string",
		"proxy.all_proxy": "string", "proxy.no_proxy": "string",
	}
	for name, kind := range proxySchema {
		if got := helpDoc.ConfigSchema[name]; got != kind {
			t.Errorf("config_schema[%q] = %q, want %q", name, got, kind)
		}
	}
	for _, name := range []string{"inherit_env", "proxy.inherit_env"} {
		if _, present := helpDoc.ConfigSchema[name]; present {
			t.Errorf("config_schema exposes unexpected ambient inheritance key %q", name)
		}
	}
	all := []string{}
	err = filepath.WalkDir(filepath.Join(root, "skills"), func(path string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if d.IsDir() || !strings.HasSuffix(path, ".md") {
			return nil
		}
		data, e := os.ReadFile(path)
		if e != nil {
			return e
		}
		all = append(all, string(data))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for name := range proxySchema {
		if !slices.ContainsFunc(all, func(doc string) bool { return strings.Contains(doc, "`"+name+"`") }) {
			t.Errorf("skills omit the CLI's %q configuration key", name)
		}
	}
	commandRE := regexp.MustCompile("(?m)(?:^|[;|&])\\s*csm\\s+([^\\n`]+)")
	inlineRE := regexp.MustCompile("`(csm\\s+[^`]+)`")
	for _, doc := range all {
		for _, m := range commandRE.FindAllStringSubmatch(doc, -1) {
			checkSkillInvocation(t, m[1], find, false)
		}
		for _, m := range inlineRE.FindAllStringSubmatch(doc, -1) {
			checkSkillInvocation(t, m[1], find, false)
		}
	}
	// Complete fenced shell commands must supply required flags.
	for _, doc := range all {
		lines := strings.Split(doc, "\n")
		fenced := false
		var invocation string
		for _, line := range lines {
			if strings.HasPrefix(strings.TrimSpace(line), "```") {
				fenced = !fenced
				if invocation != "" {
					checkSkillInvocation(t, invocation, find, true)
					invocation = ""
				}
				continue
			}
			if !fenced {
				continue
			}
			trimmed := strings.TrimSpace(line)
			if invocation != "" {
				invocation += " " + trimmed
			} else if strings.Contains(trimmed, "csm ") {
				invocation = trimmed
			}
			if invocation != "" && !strings.HasSuffix(strings.TrimSpace(invocation), "\\") {
				checkSkillInvocation(t, invocation, find, true)
				invocation = ""
			}
		}
	}
}

func checkSkillInvocation(t *testing.T, line string, find func([]string) (*skillCommand, int), required bool) {
	t.Helper()
	line = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(line), "\\"))
	if i := strings.Index(line, " #"); i >= 0 {
		line = line[:i]
	}
	fields := strings.Fields(line)
	pos := -1
	for i, f := range fields {
		if f == "csm" {
			pos = i
			break
		}
	}
	if pos < 0 {
		return
	}
	args := fields[pos+1:]
	if len(args) == 0 {
		return
	}
	words := []string{}
	for _, x := range args {
		if strings.HasPrefix(x, "-") {
			break
		}
		words = append(words, strings.Trim(x, "\"'<>[]{}.,"))
	}
	if len(words) > 0 && strings.Contains(args[0], "<") {
		return
	}
	cmd, n := find(words)
	if n == 0 {
		t.Errorf("unknown csm command in %q", line)
		return
	}
	known := map[string]bool{"-h": true, "--help": true}
	req := map[string]bool{}
	for _, f := range cmd.Flags {
		known["--"+f.Name] = true
		if len(f.Name) == 1 {
			known["-"+f.Name] = true
		}
		if f.Required {
			req["--"+f.Name] = false
		}
	}
	for i := 0; i < len(args); i++ {
		x := strings.Trim(args[i], "\"'<>[]{}.,")
		if !strings.HasPrefix(x, "-") {
			continue
		}
		name := strings.SplitN(x, "=", 2)[0]
		if !known[name] {
			t.Errorf("flag %s is not valid for csm %s", name, strings.Join(words, " "))
		}
		if _, ok := req[name]; ok {
			req[name] = true
		}
	}
	if required {
		for name, seen := range req {
			if !seen {
				t.Errorf("complete invocation %q omits required flag %s", line, name)
			}
		}
	}
}

func TestSkillGuidanceHasNoObsoleteBuiltinAdapterInstructions(t *testing.T) {
	root := filepath.Clean(filepath.Join("..", ".."))
	for _, skill := range []string{"csm-expand", "csm-maintain"} {
		base := filepath.Join(root, "skills", skill)
		if err := filepath.WalkDir(base, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() || !strings.HasSuffix(path, ".md") {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for _, stale := range []string{"internal/executor/builtins", "contracttest.Run", "contracttest.RunRegistration", "internal/executor/<name>"} {
				if strings.Contains(string(data), stale) {
					t.Errorf("%s contains obsolete instruction %q", path, stale)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSkillSDKReferencesExist(t *testing.T) {
	root := filepath.Clean(filepath.Join("..", ".."))
	sdk := filepath.Join(root, "sdk", "go")
	for _, pkg := range []string{"cepp", "isolation", "auth", "resources", "plugin", "plugintest"} {
		cmd := exec.Command("go", "list", "./"+pkg)
		cmd.Dir = sdk
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off", "GOSUMDB=off")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("SDK package %s: %v\n%s", pkg, err, out)
		}
	}
	if info, err := os.Stat(filepath.Join(sdk, "examples", "refplugin")); err != nil || !info.IsDir() {
		t.Fatalf("refplugin example missing: %v", err)
	}
	build := exec.Command("go", "build", "-o", "/dev/null", "./examples/refplugin")
	build.Dir = sdk
	build.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off", "GOSUMDB=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("refplugin build: %v\n%s", err, out)
	}
	for _, symbol := range []string{
		"plugin.Serve", "plugin.RunCLI", "plugin.ProbeBinaryVersion", "resources.LoadSnapshot", "resources.StageToSession", "resources.WriteStable",
		"auth.InspectPrerequisites", "auth.RedactingWriter", "cepp.BuildManifest", "cepp.WriteManifest", "cepp.StagePackage",
		"isolation.ExtractSecretValuesWithOptions", "isolation.SnapshotPathsTiered", "isolation.ValidateSafeProxyEnvValue",
		"isolation.ErrSnapshotConcurrentMutation",
		"plugintest.Harness", "plugintest.FakeCLI", "plugintest.CheckBasics",
	} {
		cmd := exec.Command("go", "doc", "github.com/GilbertXD/CSM/sdk/go/"+symbol)
		cmd.Dir = sdk
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off", "GOSUMDB=off")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("SDK symbol %s: %v\n%s", symbol, err, out)
		}
	}
	refRE := regexp.MustCompile(`github\.com/GilbertXD/CSM/sdk/go/[A-Za-z0-9_./]+`)
	if err := filepath.WalkDir(filepath.Join(root, "skills"), func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".md") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, ref := range refRE.FindAllString(string(data), -1) {
			cmd := exec.Command("go", "doc", ref)
			cmd.Dir = sdk
			cmd.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off", "GOSUMDB=off")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("SDK reference %s in %s: %v\n%s", ref, path, err, out)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// Use the standalone CEPP fixture with a real CLI identity. Its native
// profile exercises acceptance without contacting any provider.
func TestSkillDriverStagesAndReusesWithoutReplay(t *testing.T) {
	binary := buildCSM(t)
	pkg := buildCEPPPackage(t, "-ldflags", "-X main.fixtureProfile=native")
	work := t.TempDir()
	if err := os.Chmod(work, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", filepath.Dir(binary)+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CSM_PLUGINS_DIR", filepath.Join(t.TempDir(), "destination"))
	// Include settings for a candidate that has not yet been installed.
	// Neither the scratch store nor its evidence should see unrelated settings.
	config := writeResponseFile(t, `{"test-plugin":{"scenario":"onboarding_counts"},"fake":{"scenario":"transient_tls_then_pass"},"default_effort":"high"}`)
	t.Setenv("CSM_CONFIG", config)
	invoke := func(phase, want string, extra ...string) {
		t.Helper()
		args := []string{"../../skills/csm-expand/scripts/onboard.py", phase, "test-plugin", "/bin/sh", "--work", work}
		cmd := exec.CommandContext(t.Context(), "python3", append(args, extra...)...)
		output, err := cmd.CombinedOutput()
		var result struct{ State, Reason string }
		if json.Unmarshal(output, &result) != nil || result.State == "" {
			t.Fatalf("%s did not produce JSON: %v %s", phase, err, output)
		}
		if result.State == "blocked" {
			if err == nil || result.Reason != want {
				t.Fatalf("%s expected %s, got %s", phase, want, output)
			}
		} else if err != nil || result.State != want {
			t.Fatalf("%s expected %s, got %s (%v)", phase, want, output, err)
		}
	}
	invoke("discover", "research")
	invoke("stage", "isolation_mismatch", "--package", pkg, "--isolation", "host")
	invoke("stage", "required_capability_missing", "--package", pkg, "--require", "native_sandbox")
	invoke("stage", "offline_ready", "--package", pkg)
	for _, file := range []string{"config.json", "policy.json", "preview.json"} {
		raw := string(readExecutorFile(t, filepath.Join(work, file)))
		if strings.Contains(raw, "transient_tls_then_pass") || !json.Valid([]byte(raw)) {
			t.Fatalf("invalid or unscoped scratch evidence in %s", file)
		}
	}
	scoped := string(readExecutorFile(t, filepath.Join(work, "config.json")))
	if !strings.Contains(scoped, "onboarding_counts") || !strings.Contains(scoped, "high") {
		t.Fatal("target or global settings missing from scratch configuration")
	}
	policyPath := filepath.Join(work, "policy.json")
	policy := readExecutorFile(t, policyPath)
	if err := os.WriteFile(policyPath, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	invoke("accept", "stage_required_or_selection_changed")
	if err := os.WriteFile(policyPath, policy, 0o600); err != nil {
		t.Fatal(err)
	}
	invoke("publish", "live_acceptance_required")
	invoke("accept", "stage_required_or_selection_changed", "--auth-mode", "native_ambient")
	live := filepath.Join(work, "live.json")
	assertNoFile := func(path string) {
		t.Helper()
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("unexpected side effect at %s: %v", path, err)
		}
	}
	assertNoFile(live)
	assertNoFile(filepath.Join(os.Getenv("CSM_PLUGINS_DIR"), "test-plugin"))
	// An interrupted attempt cannot silently spend the budget a second time.
	if err := os.WriteFile(live, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	invoke("accept", "live_attempt_already_started")
	turns := filepath.Join(work, "plugins", "test-plugin", "bin", ".turns")
	assertNoFile(turns)
	if err := os.Remove(live); err != nil {
		t.Fatal(err)
	}
	invoke("accept", "accepted")
	first := string(readExecutorFile(t, live))
	invoke("accept", "accepted")
	if first == "" || string(readExecutorFile(t, live)) != first {
		t.Fatal("repeated acceptance overwrote the original evidence")
	}
	invoke("publish", "published")
	if raw := string(readExecutorFile(t, filepath.Join(work, "published-preview.json"))); !strings.Contains(raw, "dry_run") {
		t.Fatal("missing destination preview")
	}
	// T01 / A2: Published plugin with valid legacy G1-G8 binding but NO capability
	// audit must return `needs_audit` rather than complete `reuse`!
	invoke("discover", "needs_audit")
	invoke("discover", "isolation_mismatch", "--isolation", "native")
	invoke("discover", "needs_audit", "--isolation", "configuration")
	invoke("discover", "required_capability_missing", "--require", "provider_request_limit")
	invoke("stage", "needs_audit", "--package", filepath.Join(work, "absent"))
	assertNoFile(filepath.Join(os.Getenv("CSM_PLUGINS_DIR"), "test-plugin", "bin", ".turns"))
	if got := string(readExecutorFile(t, turns)); got != "new\ncontinue\n" {
		t.Fatalf("expected only combined acceptance and continuation, got %q", got)
	}

	// Now bind complete capability audit evidence to the destination store WITHOUT
	// replaying live turns -> `discover` must now return complete `reuse`!
	destStore, err := pluginhost.New(os.Getenv("CSM_PLUGINS_DIR"))
	if err != nil {
		t.Fatal(err)
	}
	destRec, err := destStore.Inspect(t.Context(), "test-plugin")
	if err != nil {
		t.Fatal(err)
	}
	destReg := destStore.Registration(destRec)
	destVerif, err := destStore.LoadVerification(t.Context(), "test-plugin")
	if err != nil {
		t.Fatal(err)
	}
	var policyDigest string
	if p, pErr := destStore.LatestPolicy(t.Context(), "test-plugin"); pErr == nil && p.Status == "valid" {
		policyDigest = p.SHA256
	}
	var completeCaps []audit.CapabilityRecord
	for _, item := range audit.DefaultCatalog() {
		declared, hasBit := audit.AdapterDeclares(destReg, item.ID)
		if hasBit && !declared {
			completeCaps = append(completeCaps, audit.CapabilityRecord{
				Capability:    item.ID,
				Status:        audit.StatusUnsupported,
				NativeSupport: audit.NativeUnsupported,
				NativeEvidence: []audit.EvidenceRef{{
					TargetVersion: destVerif.CLIVersion.Normalized, Source: "cli_help", Detail: "not supported natively",
				}},
			})
			continue
		}
		completeCaps = append(completeCaps, audit.CapabilityRecord{
			Capability:      item.ID,
			Status:          audit.StatusVerified,
			NativeSupport:   audit.NativeSupported,
			AdapterDeclared: true,
			PositiveTested:  true,
			NegativeTested:  true,
			LiveVerified:    true,
			HostObserved:    []registry.EvidenceItem{{Name: "probe", Detail: "verified"}},
		})
	}
	ab := pluginhost.NewAuditBinding(destVerif.VerificationBinding, policyDigest, destRec.Manifest.EffectiveSandboxOwner())
	if err := destStore.SaveAudit(t.Context(), "test-plugin", pluginhost.AuditRecord{
		AuditBinding: ab,
		Capabilities: completeCaps,
	}); err != nil {
		t.Fatal(err)
	}
	invoke("discover", "reuse")
	invoke("discover", "reuse", "--isolation", "configuration")
	invoke("stage", "reuse", "--package", filepath.Join(work, "absent"))
	assertNoFile(filepath.Join(os.Getenv("CSM_PLUGINS_DIR"), "test-plugin", "bin", ".turns"))
}
