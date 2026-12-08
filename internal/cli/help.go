package cli

import (
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"

	"github.com/GilbertXD/CSM/internal/orchestration"
	"github.com/GilbertXD/CSM/internal/storage"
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

func runHelp(flags *flag.FlagSet, args []string, stdout, stderr io.Writer) int {
	if err := flags.Parse(args); err != nil {
		return commandError(stdout, stderr, "invalid_arguments", err.Error())
	}
	cmd := &rootCommand
	path := flags.Args()
	for i, name := range path {
		cmd = cmd.child(name)
		if cmd == nil {
			return unknownCommand(stdout, stderr, path[:i+1])
		}
	}
	return showHelp(cmd, flagValue[bool](flags, "json"), stdout, stderr)
}

func showHelp(cmd *CommandSpec, asJSON bool, stdout, stderr io.Writer) int {
	if asJSON {
		doc := struct {
			CommandSpec
			ConfigSchema map[string]string `json:"config_schema"`
		}{describeCommand(cmd), configSchema()}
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
		"ok": false, "error": map[string]string{"code": code, "message": message},
	})
	return 1
}

const skillProtocolVersion = "p4.5"

func versionInfo() any {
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
	stateDir, err := defaultCSMPath("runs")
	if err != nil {
		stateDir = filepath.Join("~", ".csm", "runs")
	}
	configPath, err := defaultCSMPath("config.json")
	if err != nil {
		configPath = filepath.Join("~", ".csm", "config.json")
	}
	return struct {
		Name                 string   `json:"name"`
		Version              string   `json:"version"`
		Commit               string   `json:"commit"`
		GoVersion            string   `json:"go_version"`
		StorageSchemaVersion int      `json:"storage_schema_version"`
		GraphVersion         string   `json:"graph_version"`
		SkillProtocolVersion string   `json:"skill_protocol_version"`
		DefaultStateDir      string   `json:"default_state_dir"`
		DefaultConfigPath    string   `json:"default_config_path"`
		Executors            []string `json:"executors"`
	}{
		Name: "CSM", Version: version, Commit: commit, GoVersion: goVersion,
		StorageSchemaVersion: storage.StorageSchemaVersion, GraphVersion: orchestration.GraphVersion,
		SkillProtocolVersion: skillProtocolVersion, DefaultStateDir: stateDir, DefaultConfigPath: configPath,
		Executors: registeredExecutorNames(),
	}
}

// Use the same field names as the runtime JSON decoder, including nested keys.
func configSchema() map[string]string {
	schema := make(map[string]string)
	describeConfigFields(schema, reflect.TypeFor[runtimeConfig](), "")
	return schema
}

func describeConfigFields(schema map[string]string, config reflect.Type, prefix string) {
	for i := 0; i < config.NumField(); i++ {
		field := config.Field(i)
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if !field.IsExported() || name == "-" {
			continue
		}
		if name == "" {
			name = field.Name
		}
		key := prefix + name
		if field.Type.Kind() == reflect.Struct {
			schema[key] = "object"
			describeConfigFields(schema, field.Type, key+".")
			continue
		}
		schema[key] = field.Type.Kind().String()
	}
}
