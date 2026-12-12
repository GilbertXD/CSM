package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"io/fs"
	"slices"
	"strings"
	"time"

	"github.com/GilbertXD/CSM/internal/executor/acceptance"
	"github.com/GilbertXD/CSM/internal/executor/pluginhost"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/internal/workflow"
)

func (app application) persistEnvironmentVerification(ctx context.Context, reg registry.Registration, pinned registry.RunConfig, report acceptance.Report) (registry.VerificationStatus, error) {
	if reg.Plugin == nil {
		return registry.VerificationStatus{Status: "missing"}, nil
	}
	if app.plugins == nil {
		return registry.VerificationStatus{}, errors.New("plugin verification store is unavailable")
	}
	binding, err := pluginhost.NewVerificationBinding(*reg.Plugin, report.CLIVersion, pinned.Config, pinned.Auth)
	if err != nil {
		return registry.VerificationStatus{}, err
	}
	record := pluginhost.VerificationRecord{
		VerificationBinding: binding, Mode: report.Mode, Summary: report.Summary, Gates: report.Gates, VerifiedAt: time.Now().UTC(),
	}
	// Publish a completed report even when the verification deadline caused
	// probe failures, so an older approval cannot mask failed re-verification.
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if err := app.plugins.SaveVerification(saveCtx, reg.Name, record); err != nil {
		return registry.VerificationStatus{}, err
	}
	return record.ValidateBinding(binding), nil
}

func (app application) boundStatus(ctx context.Context, reg registry.Registration, binding pluginhost.VerificationBinding) registry.VerificationStatus {
	if app.plugins == nil || reg.Plugin == nil {
		return registry.VerificationStatus{Status: "missing"}
	}
	record, err := app.plugins.BoundVerification(ctx, reg.Name, binding)
	if errors.Is(err, fs.ErrNotExist) {
		return registry.VerificationStatus{Status: "missing", Reason: "No verification record is saved."}
	}
	if err != nil {
		return registry.VerificationStatus{Status: "stale", Reason: "The saved verification record could not be read."}
	}
	return record.ValidateBinding(binding)
}

func (app application) probeEnvironmentStatus(ctx context.Context, reg registry.Registration, raw json.RawMessage, auth registry.AuthSelector, instanceName, workspace string) registry.VerificationStatus {
	if reg.Plugin == nil || app.plugins == nil {
		return registry.VerificationStatus{Status: "missing"}
	}
	pinned, err := prepareExecutorRun(ctx, reg, raw, auth, instanceName, workspace)
	if err != nil {
		return registry.VerificationStatus{Status: "stale", Reason: "Could not resolve the effective executor configuration and auth selection."}
	}
	cli := reg.ProbeVersion(ctx, pinned.Config)
	if !cli.ProbeOK {
		return registry.VerificationStatus{Status: "stale", Reason: "Could not establish the current target CLI identity."}
	}
	binding, err := pluginhost.NewVerificationBinding(*reg.Plugin, cli, pinned.Config, pinned.Auth)
	if err != nil {
		return registry.VerificationStatus{Status: "stale", Reason: "Could not establish the current verification binding."}
	}
	return app.boundStatus(ctx, reg, binding)
}

func (app application) verifyBuilderEnvironment(ctx context.Context, req workflow.RunRequest) error {
	reg, err := app.selectedRegistration(req.ExecutorSelection.Builder)
	if err != nil {
		return err
	}
	if err := app.pluginRecords[reg.Name].CheckSandboxComposition(); err != nil {
		return executorVersionError{"policy_unsupported", err.Error()}
	}
	opts := req.BuilderEnvironment
	if opts.AllowUnverified || ((reg.Plugin == nil || reg.Simulated) && !opts.RequireLiveVerified) {
		return nil
	}
	status := registry.VerificationStatus{Status: "missing"}
	if reg.Plugin != nil {
		pin := req.BuilderCLIVersion
		binding, err := pluginhost.NewVerificationBinding(*reg.Plugin, registry.CLIVersionReport{
			BinaryPath: pin.BinaryPath, BinarySHA256: pin.BinarySHA256, Raw: pin.Raw, Normalized: pin.Normalized,
		}, req.BuilderConfig, req.BuilderAuth)
		if err != nil {
			status = registry.VerificationStatus{Status: "stale", Reason: "Could not establish the current verification binding."}
		} else {
			status = app.boundStatus(ctx, reg, binding)
		}
	}
	if status.Status == "valid" && status.OK {
		if !opts.RequireLiveVerified || status.Mode == registry.VerificationLive && status.LiveAuthVerified && !reg.Simulated {
			return nil
		}
		status.Reason = "This run requires a passing live authentication verification."
	}
	if status.Reason == "" {
		status.Reason = "No passing bound executor environment verification is available."
	}
	return executorVersionError{"executor_unverified_environment", status.Reason + " Use csm executors verify for the selected executor configuration and auth mode."}
}

// scanPluginsDir uses the static flag definitions to skip other option values.
// It leaves argument parsing and its command-specific diagnostics to dispatch.
func scanPluginsDir(flags *flag.FlagSet, args []string) (string, error) {
	var dir string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if !strings.HasPrefix(arg, "-") {
			continue
		}
		name, value, inline := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-"), "=")
		option := flags.Lookup(name)
		if option == nil {
			continue
		}
		if _, boolean := option.Value.(interface{ IsBoolFlag() bool }); boolean {
			continue
		}
		if !inline && i+1 < len(args) {
			i++
			value = args[i]
		}
		if name == "plugins-dir" {
			if value == "" {
				return "", errors.New("--plugins-dir must name a directory")
			}
			dir = value
		}
	}
	return dir, nil
}

func (app *application) discoverPlugins(ctx context.Context, dir string) {
	var err error
	app.plugins, err = pluginhost.New(dir, app.registry.Names()...)
	if err != nil {
		app.pluginStoreError = err
		return
	}
	records, diagnostics, err := app.plugins.Discover(ctx)
	app.pluginDiagnostics, app.pluginStoreError = diagnostics, err
	if err != nil || len(records) == 0 {
		return
	}
	merged := registry.New()
	for _, registration := range app.registry.List() {
		if err := merged.Register(registration); err != nil {
			app.pluginStoreError = err
			return
		}
	}
	app.pluginRecords = make(map[string]pluginhost.PluginRecord, len(records))
	for _, record := range records {
		name := record.Manifest.Name
		if err := merged.Register(app.plugins.Registration(record)); err != nil {
			app.pluginDiagnostics = append(app.pluginDiagnostics, pluginhost.Diagnostic{Name: name, Error: err.Error()})
			continue
		}
		app.pluginRecords[name] = record
	}
	app.registry = merged
}

type pluginInfo struct {
	Name  string `json:"name"`
	Valid bool   `json:"valid"`
	Error string `json:"error,omitempty"`
	*pluginhost.PluginRecord
}

func (app application) runPlugins(ctx context.Context, action string, flags *flag.FlagSet, args []string, stdout, stderr io.Writer) int {
	var name string
	var err error
	switch action {
	case "list", "install":
		err = flags.Parse(args)
		if err == nil && flags.NArg() != 0 {
			err = errors.New("unexpected positional argument")
		}
	default:
		name, err = parseNamedCommand(flags, args)
	}
	if err != nil {
		return commandError(stdout, stderr, "invalid_arguments", err.Error())
	}
	if app.pluginStoreError != nil {
		return commandError(stdout, stderr, "plugins_dir", app.pluginStoreError.Error())
	}

	switch action {
	case "list":
		items := make([]pluginInfo, 0, len(app.pluginRecords)+len(app.pluginDiagnostics))
		for name, record := range app.pluginRecords {
			items = append(items, pluginInfo{Name: name, Valid: true, PluginRecord: &record})
		}
		for _, diagnostic := range app.pluginDiagnostics {
			items = append(items, pluginInfo{Name: diagnostic.Name, Error: diagnostic.Error})
		}
		slices.SortFunc(items, func(a, b pluginInfo) int { return cmp.Compare(a.Name, b.Name) })
		return reportJSON(stdout, stderr, struct {
			PluginsDir string       `json:"plugins_dir"`
			Plugins    []pluginInfo `json:"plugins"`
		}{app.plugins.Dir(), items})
	case "inspect", "verify":
		inspect := app.plugins.Inspect
		if action == "verify" {
			inspect = app.plugins.Verify
		}
		record, err := inspect(ctx, name)
		if err != nil {
			info := pluginInfo{Name: name, Error: err.Error()}
			if record.Manifest.Name != "" {
				info.PluginRecord = &record
			}
			writeJSON(stdout, stderr, info)
			return 1
		}
		return reportJSON(stdout, stderr, pluginInfo{Name: name, Valid: true, PluginRecord: &record})
	case "install":
		record, err := app.installPlugin(ctx, flags)
		if err != nil {
			return pluginCommandError(stdout, stderr, "plugin_install", err)
		}
		return reportJSON(stdout, stderr, pluginInfo{Name: record.Manifest.Name, Valid: true, PluginRecord: &record})
	case "remove":
		store, err := openStore(flags)
		if err == nil {
			err = app.plugins.Remove(ctx, name, store.HasActiveLockedRunForExecutor)
		}
		if err != nil {
			return pluginCommandError(stdout, stderr, "plugin_remove", err)
		}
		return reportJSON(stdout, stderr, map[string]string{"removed": name})
	}
	return commandError(stdout, stderr, "invalid_arguments", "unknown plugin command")
}

func (app application) installPlugin(ctx context.Context, flags *flag.FlagSet) (pluginhost.PluginRecord, error) {
	source := flagValue[string](flags, "from")
	if source == "" {
		return pluginhost.PluginRecord{}, errors.New("--from must name a plugin source directory")
	}
	if flagValue[bool](flags, "verified") {
		store, err := openStore(flags)
		if err != nil {
			return pluginhost.PluginRecord{}, err
		}
		return app.plugins.Promote(ctx, source, flagValue[bool](flags, "upgrade"), store.HasActiveLockedRunForExecutor)
	}
	if !flagValue[bool](flags, "upgrade") {
		return app.plugins.Install(ctx, source)
	}
	store, err := openStore(flags)
	if err != nil {
		return pluginhost.PluginRecord{}, err
	}
	return app.plugins.Upgrade(ctx, source, store.HasActiveLockedRunForExecutor)
}

func pluginCommandError(stdout, stderr io.Writer, code string, err error) int {
	var inUse *pluginhost.ErrPluginInUse
	switch {
	case errors.As(err, &inUse):
		code = "plugin_in_use"
	case errors.Is(err, pluginhost.ErrPluginExists):
		code = "plugin_exists"
	}
	return commandError(stdout, stderr, code, err.Error())
}

func pluginSnapshot(name string, plugin registry.PluginMetadata) workflow.PluginSnapshot {
	return workflow.PluginSnapshot{
		Name: name, PluginVersion: plugin.PluginVersion, ProtocolVersion: plugin.ProtocolVersion,
		ManifestSHA256: plugin.ManifestSHA256, BinaryPath: plugin.EntryPath, BinarySHA256: plugin.EntrySHA256,
	}
}

func (app application) verifyBuilderPlugin(ctx context.Context, req workflow.RunRequest) error {
	pin := req.BuilderPlugin
	if pin.IsZero() {
		if reg, ok := app.registry.Lookup(req.ExecutorSelection.Builder); ok && reg.Plugin != nil {
			return executorVersionError{"executor_plugin_changed", "Run has no pinned Builder plugin identity."}
		}
		return nil
	}
	if app.plugins != nil {
		record, err := app.plugins.Inspect(ctx, pin.Name)
		if err == nil && app.pluginRecords[pin.Name].ManifestSHA256 == record.ManifestSHA256 &&
			pluginSnapshot(pin.Name, registry.PluginMetadata{
				PluginVersion: record.Manifest.PluginVersion, ProtocolVersion: record.Manifest.ProtocolVersion,
				ManifestSHA256: record.ManifestSHA256, EntryPath: record.EntryPath, EntrySHA256: record.Manifest.EntrySHA256,
			}) == pin {
			return nil
		}
	}
	return executorVersionError{"executor_plugin_changed", "Builder plugin manifest or executable changed or is unavailable."}
}
