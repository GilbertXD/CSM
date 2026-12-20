package cli

import (
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"

	"github.com/GilbertXD/CSM/internal/executor/pluginhost"
	"github.com/GilbertXD/CSM/internal/instance"
	"github.com/GilbertXD/CSM/internal/resources"
	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
)

func helpRequested(flags *flag.FlagSet, args []string) bool {
	// Respect flag values and the end-of-options marker so that a task or
	// another string argument can contain the literal text "--help".
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if !strings.HasPrefix(arg, "-") {
			continue
		}
		name, value, hasValue := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-"), "=")
		f := flags.Lookup(name)
		if f == nil {
			continue
		}
		if name == "help" || name == "h" {
			enabled, _ := strconv.ParseBool(value)
			if !hasValue || enabled {
				return true
			}
		}
		if _, isBool := f.Value.(interface{ IsBoolFlag() bool }); !hasValue && !isBool {
			i++
		}
	}
	return false
}

func (app application) runHelp(root *CommandSpec, flags *flag.FlagSet, args []string, stdout, stderr io.Writer) int {
	if err := flags.Parse(args); err != nil {
		return commandError(stdout, stderr, "invalid_arguments", err.Error())
	}
	cmd := root
	path := flags.Args()
	for i, name := range path {
		cmd = cmd.child(name)
		if cmd == nil {
			return unknownCommand(stdout, stderr, path[:i+1])
		}
	}
	return app.showHelp(cmd, flagValue[bool](flags, "json"), stdout, stderr)
}

func (app application) showHelp(cmd *CommandSpec, asJSON bool, stdout, stderr io.Writer) int {
	if asJSON {
		doc := struct {
			CommandSpec
			ConfigSchema map[string]string `json:"config_schema"`
		}{describeCommand(cmd), app.configSchema()}
		if !writeJSON(stdout, stderr, doc) {
			return 1
		}
		return 0
	}

	var out strings.Builder
	fmt.Fprintf(&out, "%s\n\nUsage: %s\n", cmd.Summary, cmd.Usage)
	if cmd.AliasFor != "" {
		fmt.Fprintf(&out, "\nAlias for: csm %s\n", cmd.AliasFor)
	}
	if len(cmd.Aliases) != 0 {
		fmt.Fprintf(&out, "\nAliases: %s\n", strings.Join(cmd.Aliases, ", "))
	}
	if len(cmd.Subcommands) != 0 {
		out.WriteString("\nSubcommands:\n")
		for _, sub := range cmd.Subcommands {
			fmt.Fprintf(&out, "  %-12s %s\n", sub.Name, sub.Summary)
		}
	}
	out.WriteString("\nFlags:\n")
	for _, spec := range describeFlags(cmd) {
		required := ""
		if spec.Required {
			required = ", required"
		}
		prefix := "--"
		if len(spec.Name) == 1 {
			prefix = "-"
		}
		fmt.Fprintf(&out, "  %s%s <%s> (default %s%s)\n      %s\n",
			prefix, spec.Name, spec.Type, flagDefaultText(spec), required, spec.Description)
	}
	out.WriteString("\nExit codes:\n")
	for _, exit := range cmd.ExitCodes {
		fmt.Fprintf(&out, "  %-4d %s\n", exit.Code, exit.Description)
	}
	out.WriteString("\nExamples:\n")
	for _, example := range cmd.Examples {
		fmt.Fprintf(&out, "  %s\n", example)
	}
	if _, err := io.WriteString(stdout, out.String()); err != nil {
		fmt.Fprintf(stderr, "[CSM] Write help: %q\n", err.Error())
		return 1
	}
	return 0
}

func describeCommand(cmd *CommandSpec) CommandSpec {
	description := *cmd
	description.Flags = describeFlags(cmd)
	if len(cmd.Subcommands) != 0 {
		description.Subcommands = make([]CommandSpec, len(cmd.Subcommands))
		for i := range cmd.Subcommands {
			description.Subcommands[i] = describeCommand(&cmd.Subcommands[i])
		}
	}
	return description
}

func describeFlags(cmd *CommandSpec) []FlagSpec {
	flags := cmd.newFlagSet()
	specs := make([]FlagSpec, 0, len(cmd.Flags)+len(helpFlags))
	for _, group := range [][]FlagSpec{cmd.Flags, helpFlags} {
		for _, spec := range group {
			f := flags.Lookup(spec.Name)
			spec.Default = f.Value.(flag.Getter).Get()
			if spec.Type == "duration" {
				spec.Default = f.DefValue
			}
			spec.Description = f.Usage
			specs = append(specs, spec)
		}
	}
	return specs
}

func flagDefaultText(spec FlagSpec) string {
	if spec.Type == "string" {
		return strconv.Quote(spec.Default.(string))
	}
	return fmt.Sprint(spec.Default)
}

func unknownCommand(stdout, stderr io.Writer, path []string) int {
	return commandError(stdout, stderr, "unknown_command", fmt.Sprintf("unknown command %q", strings.Join(path, " ")))
}

func commandError(stdout, stderr io.Writer, code, message string) int {
	writeJSON(stdout, stderr, map[string]any{
		"ok": false, "status": "failed", "error": map[string]string{"code": code, "message": message},
	})
	return 1
}

const skillProtocolVersion = "m01.6"

// packageVersion is set by the archive builder. Source builds use Go module metadata.
var packageVersion string

func (app application) versionInfo() any {
	version, commit, goVersion := "(devel)", "unknown", runtime.Version()
	if build, ok := debug.ReadBuildInfo(); ok {
		if build.Main.Version != "" {
			version = build.Main.Version
		}
		if build.GoVersion != "" {
			goVersion = build.GoVersion
		}
		for _, setting := range build.Settings {
			if setting.Key == "vcs.revision" && setting.Value != "" {
				commit = setting.Value
				break
			}
		}
	}
	if packageVersion != "" {
		version = packageVersion
	}
	stateDir, err := defaultCSMPath("runs")
	if err != nil {
		stateDir = filepath.Join("~", ".csm", "runs")
	}
	configPath, err := defaultCSMPath("config.json")
	if err != nil {
		configPath = filepath.Join("~", ".csm", "config.json")
	}
	instancesDir, err := instance.DefaultDir()
	if err != nil {
		instancesDir = filepath.Join("~", ".csm", "instances")
	}
	pluginsDir, err := pluginhost.DefaultDir()
	if err != nil {
		pluginsDir = filepath.Join("~", ".csm", "plugins")
	}
	resourcesDir, err := resources.DefaultDir()
	if err != nil {
		resourcesDir = filepath.Join("~", ".csm", "resources")
	}
	return struct {
		Name                   string   `json:"name"`
		Version                string   `json:"version"`
		Commit                 string   `json:"commit"`
		GoVersion              string   `json:"go_version"`
		StorageSchemaVersion   int      `json:"storage_schema_version"`
		TaskPlanSchema         int      `json:"task_plan_storage_schema_version"`
		TaskPlanSchemaV2       int      `json:"task_plan_v2_storage_schema_version"`
		TaskPlanSchemaReval    int      `json:"task_plan_revalidate_storage_schema_version"`
		TaskPlanGraph          string   `json:"task_plan_graph_version"`
		GraphVersion           string   `json:"graph_version"`
		SkillProtocolVersion   string   `json:"skill_protocol_version"`
		ResourcesSchemaVersion int      `json:"resources_schema_version"`
		DefaultStateDir        string   `json:"default_state_dir"`
		DefaultConfigPath      string   `json:"default_config_path"`
		DefaultInstancesDir    string   `json:"default_instances_dir"`
		DefaultPluginsDir      string   `json:"default_plugins_dir"`
		DefaultResourcesDir    string   `json:"default_resources_dir"`
		PluginProtocolVersion  string   `json:"plugin_protocol_version"`
		Executors              []string `json:"executors"`
	}{
		Name: "CSM", Version: version, Commit: commit, GoVersion: goVersion,
		StorageSchemaVersion: storage.StaticSchema, GraphVersion: storage.StaticGraph,
		TaskPlanSchema: storage.PlanSchema, TaskPlanSchemaV2: storage.PlanSchemaV2, TaskPlanSchemaReval: storage.PlanSchemaRevalidate, TaskPlanGraph: storage.PlanGraph,
		SkillProtocolVersion: skillProtocolVersion, ResourcesSchemaVersion: resources.SchemaVersion,
		DefaultStateDir: stateDir, DefaultConfigPath: configPath,
		DefaultInstancesDir: instancesDir, DefaultPluginsDir: pluginsDir, DefaultResourcesDir: resourcesDir,
		PluginProtocolVersion: cepp.ProtocolVersion,
		Executors:             app.registry.Names(),
	}
}

func (app application) configSchema() map[string]string {
	schema := map[string]string{
		"default_model": "string", "default_effort": "string", proxyConfigKey: "object",
		"proxy.http_proxy": "string", "proxy.https_proxy": "string", "proxy.all_proxy": "string", "proxy.no_proxy": "string",
	}
	for _, reg := range app.registry.List() {
		if reg.Name == proxyConfigKey {
			continue
		}
		schema[reg.Name] = "object"
		for key, description := range reg.ConfigSchema {
			schema[reg.Name+"."+key] = description
		}
	}
	return schema
}
