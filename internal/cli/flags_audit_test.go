package cli

import (
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/GilbertXD/CSM/internal/executor/pluginhost"
	"github.com/GilbertXD/CSM/internal/executor/registry"
)

func TestFlagHelpersHandleNilAndUnregisteredFlags(t *testing.T) {
	if got := flagValue[string](nil, "config"); got != "" {
		t.Fatalf("nil FlagSet string value = %q, want empty", got)
	}
	if got := flagValue[bool](nil, "live-auth"); got {
		t.Fatal("nil FlagSet bool value = true, want false")
	}
	if flagWasSet(nil, "config") {
		t.Fatal("nil FlagSet reported flag as set")
	}

	flags := flag.NewFlagSet("test", flag.ContinueOnError)
	if got := flagValue[string](flags, "unregistered"); got != "" {
		t.Fatalf("unregistered string value = %q, want empty", got)
	}
	if got := flagValue[int](flags, "unregistered"); got != 0 {
		t.Fatalf("unregistered int value = %d, want 0", got)
	}
	if flagWasSet(flags, "unregistered") {
		t.Fatal("unregistered flag reported as set")
	}
}

func TestInstancesInspectPluginDoesNotPanicAndHonorsConfig(t *testing.T) {
	binary := buildCSM(t)
	source := buildCEPPPackage(t, "-ldflags", "-X main.fixtureProfile=native")
	t.Setenv("HOME", t.TempDir())
	useEmptyCLIConfig(t)
	plugins := filepath.Join(t.TempDir(), "plugins")
	instances := filepath.Join(t.TempDir(), "instances")
	t.Setenv("CSM_PLUGINS_DIR", plugins)
	t.Setenv("CSM_STATE_DIR", t.TempDir())

	store, err := pluginhost.New(plugins)
	if err != nil {
		t.Fatal(err)
	}
	installed, err := store.Install(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	reg := store.Registration(installed)
	auth := registry.AuthSelector{Mode: registry.AuthNativeAmbient}

	runProcessDiscovery(t, binary, 0, new(map[string]any),
		"instances", "create", "--name", "verified-inst", "--executor", reg.Name,
		"--instances-dir", instances, "--auth-mode", string(auth.Mode))

	pinned, err := prepareExecutorRun(t.Context(), reg, reg.DefaultConfig(), auth, "verified-inst", "")
	if err != nil {
		t.Fatal(err)
	}
	cli := reg.ProbeVersion(t.Context(), pinned.Config)
	if !cli.ProbeOK {
		t.Fatalf("version probe failed: %+v", cli)
	}
	binding, err := pluginhost.NewVerificationBinding(*reg.Plugin, cli, pinned.Config, pinned.Auth)
	if err != nil {
		t.Fatal(err)
	}
	record := pluginhost.VerificationRecord{VerificationBinding: binding, Mode: registry.VerificationLive}
	for i := 1; i <= 8; i++ {
		record.Gates = append(record.Gates, registry.GateResult{ID: fmt.Sprintf("G%d", i), Status: registry.GatePassed})
	}
	record.Gates[6].Checks = []registry.GateCheck{{Name: registry.LiveAuthProbeCheck, Status: registry.GatePassed}}
	record.Summary = registry.SummarizeVerification(record.Mode, record.Gates, true)
	if err := store.SaveVerification(t.Context(), reg.Name, record); err != nil {
		t.Fatal(err)
	}

	var inspected instanceInspection
	runProcessDiscovery(t, binary, 0, &inspected, "instances", "inspect", "verified-inst", "--instances-dir", instances)
	if inspected.Name != "verified-inst" || inspected.Executor != reg.Name {
		t.Fatalf("unexpected inspected instance: %+v", inspected)
	}
	if inspected.VerificationStatus.Status != "valid" || !inspected.VerificationStatus.OK || !inspected.VerificationStatus.LiveAuthVerified {
		t.Fatalf("expected valid bound verification status, got %+v", inspected.VerificationStatus)
	}

	overridePath := filepath.Join(t.TempDir(), "override.json")
	overrideBody := fmt.Sprintf(`{%q:{"target_binary":%q}}`, reg.Name, cli.BinaryPath)
	if err := os.WriteFile(overridePath, []byte(overrideBody), 0o600); err != nil {
		t.Fatal(err)
	}
	var overridden instanceInspection
	runProcessDiscovery(t, binary, 0, &overridden, "instances", "inspect", "verified-inst", "--instances-dir", instances, "--config", overridePath)
	if overridden.VerificationStatus.Status != "stale" || overridden.VerificationStatus.OK {
		t.Fatalf("expected --config override to stale bound verification, got %+v", overridden.VerificationStatus)
	}

	var badConfig instanceInspection
	runProcessDiscovery(t, binary, 0, &badConfig, "instances", "inspect", "verified-inst", "--instances-dir", instances, "--config", filepath.Join(t.TempDir(), "missing.json"))
	if badConfig.VerificationStatus.Status != "stale" || badConfig.VerificationStatus.OK {
		t.Fatalf("expected missing --config to report stale verification without panicking, got %+v", badConfig.VerificationStatus)
	}
}

func TestCLIFlagLookupsMatchRegisteredCommandFlags(t *testing.T) {
	root := commandTree()
	commands := map[string]CommandSpec{}
	allFlags := map[string]map[string]bool{}
	var collect func(prefix string, cmd CommandSpec)
	collect = func(prefix string, cmd CommandSpec) {
		path := strings.TrimSpace(prefix + " " + cmd.Name)
		if prefix == "" {
			path = cmd.Name
		}
		commands[path] = cmd
		for _, spec := range append(append([]FlagSpec{}, helpFlags...), cmd.Flags...) {
			if allFlags[spec.Name] == nil {
				allFlags[spec.Name] = map[string]bool{}
			}
			allFlags[spec.Name][spec.Type] = true
		}
		for _, sub := range cmd.Subcommands {
			collect(path, sub)
		}
	}
	collect("", root)

	// Commands invoking shared flag-reading helpers must declare the flags they read.
	requiredByCommand := map[string][]string{
		"csm config init":         {"config"},
		"csm config show":         {"config", "state-dir"},
		"csm config validate":     {"config"},
		"csm executors list":      {"config"},
		"csm executors inspect":   {"config", "executor-config"},
		"csm executors audit":     {"config", "executor-config", "plugins-dir", "evidence"},
		"csm executors check":     {"config", "executor-config", "timeout", "workspace", "preflight", "live-auth"},
		"csm executors verify":    {"config", "executor-config", "timeout", "workspace", "mode", "step-timeout", "audit-evidence"},
		"csm instances list":      {"instances-dir"},
		"csm instances create":    {"instances-dir", "name", "executor", "executor-config"},
		"csm instances inspect":   {"instances-dir", "config"},
		"csm instances check":     {"instances-dir", "config", "executor-config", "timeout", "workspace", "preflight", "live-auth"},
		"csm instances remove":    {"instances-dir", "state-dir"},
		"csm plugins install":     {"plugins-dir", "state-dir", "from", "upgrade"},
		"csm plugins remove":      {"plugins-dir", "state-dir"},
		"csm resources list":      {"resources-dir", "type", "query"},
		"csm resources inspect":   {"resources-dir", "instances-dir", "state-dir", "version"},
		"csm resources add":       {"resources-dir", "type", "name", "from"},
		"csm resources update":    {"resources-dir", "from", "if-version"},
		"csm resources remove":    {"resources-dir", "instances-dir", "state-dir", "apply", "if-version"},
		"csm resources prune":     {"resources-dir", "instances-dir", "state-dir", "apply", "preview-digest"},
		"csm run":                 {"config", "state-dir", "instances-dir", "resources-dir", "resource-ref", "executor-config", "task", "timeout", "workspace", "allow-unverified-cli"},
		"csm resume":              {"state-dir", "run-id", "interrupt-id", "timeout", "builder-session-action", "resume-build", "resources-dir"},
		"csm status":              {"state-dir", "run-id", "rates"},
		"csm runs list":           {"state-dir", "status", "limit"},
		"csm runs inspect":        {"state-dir", "run-id"},
		"csm runs verification":   {"state-dir", "run-id"},
		"csm runs checkpoints":    {"state-dir", "run-id"},
		"csm runs diff":           {"state-dir", "run-id", "from", "to"},
		"csm runs cleanup":        {"state-dir", "run-id", "discard-dirty"},
		"csm runs recover":        {"state-dir", "run-id", "to-pause", "abort", "reason"},
		"csm help":                {"json"},
	}
	for cmdPath, required := range requiredByCommand {
		spec, ok := commands[cmdPath]
		if !ok {
			t.Fatalf("command %q missing from commandTree()", cmdPath)
		}
		fs := spec.newFlagSet()
		for _, name := range required {
			if fs.Lookup(name) == nil {
				t.Errorf("command %q does not register required flag --%s", cmdPath, name)
			}
		}
	}

	// Verify every literal flag name read via flagValue/flagWasSet in internal/cli
	// exists in commandTree() with a matching Go type.
	goTypeToSpec := map[string]string{
		"string":        "string",
		"bool":          "bool",
		"int":           "int",
		"time.Duration": "duration",
		"[]string":      "slice",
	}
	entries, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		if strings.HasSuffix(entry, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, entry, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok || len(call.Args) != 2 {
				return true
			}
			var fnName, wantType string
			switch fn := call.Fun.(type) {
			case *ast.Ident:
				fnName = fn.Name
			case *ast.IndexExpr:
				if ident, ok := fn.X.(*ast.Ident); ok {
					fnName = ident.Name
					wantType = exprText(fn.Index)
				}
			}
			if fnName != "flagValue" && fnName != "flagWasSet" {
				return true
			}
			lit, ok := call.Args[1].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			flagName, err := strconv.Unquote(lit.Value)
			if err != nil {
				t.Errorf("%s: invalid string literal %s", fset.Position(call.Pos()), lit.Value)
				return true
			}
			types, exists := allFlags[flagName]
			if !exists {
				t.Errorf("%s: %s reads unregistered flag %q", fset.Position(call.Pos()), fnName, flagName)
				return true
			}
			if fnName == "flagValue" {
				specType, known := goTypeToSpec[wantType]
				if !known || !types[specType] {
					t.Errorf("%s: flagValue[%s](%q) does not match registered types %v", fset.Position(call.Pos()), wantType, flagName, types)
				}
			}
			return true
		})
	}
}

func exprText(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return exprText(e.X) + "." + e.Sel.Name
	case *ast.ArrayType:
		return "[]" + exprText(e.Elt)
	default:
		return ""
	}
}
