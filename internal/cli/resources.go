package cli

import (
	"context"
	"errors"
	"flag"
	"io"

	"github.com/GilbertXD/CSM/internal/instance"
	"github.com/GilbertXD/CSM/internal/resources"
)

func openResourceStore(flags *flag.FlagSet) (*resources.Store, error) {
	return resources.New(flagValue[string](flags, "resources-dir"))
}

func resolveScanRoots(flags *flag.FlagSet) (instancesDir, stateDir string, err error) {
	instancesDir = flagValue[string](flags, "instances-dir")
	if instancesDir == "" {
		if flagWasSet(flags, "instances-dir") {
			return "", "", errors.New("--instances-dir must name a directory")
		}
		instancesDir, err = instance.DefaultDir()
		if err != nil {
			return "", "", err
		}
	}
	stateDir, _, err = resolveStateDir(flags)
	return instancesDir, stateDir, err
}

func (app application) runResources(ctx context.Context, action string, flags *flag.FlagSet, args []string, stdout, stderr io.Writer) int {
	invalid := func() int {
		return commandError(stdout, stderr, "invalid_arguments", "invalid resource command options. See csm resources "+action+" --help.")
	}
	fail := func(err error) int {
		return commandError(stdout, stderr, executorErrorCode(err, "resource_error"), err.Error())
	}

	var id string
	var err error
	switch action {
	case "inspect", "update", "remove":
		id, err = parseNamedCommand(flags, args)
	case "list", "add", "prune":
		err = flags.Parse(args)
	default:
		return invalid()
	}
	if err != nil || flags.NArg() != 0 {
		return invalid()
	}
	store, err := openResourceStore(flags)
	if err != nil {
		return fail(err)
	}
	var instDir, stDir string
	if action == "inspect" || action == "remove" || action == "prune" {
		instDir, stDir, err = resolveScanRoots(flags)
		if err != nil {
			return fail(err)
		}
	}
	var result any
	switch action {
	case "list":
		var items []resources.ListItem
		items, err = store.List(ctx, resources.Type(flagValue[string](flags, "type")), flagValue[string](flags, "query"))
		result = struct {
			ResourcesDir string               `json:"resources_dir"`
			Resources    []resources.ListItem `json:"resources"`
		}{ResourcesDir: store.Dir(), Resources: items}
	case "add":
		result, err = store.Add(ctx, resources.AddOptions{
			Type:            resources.Type(flagValue[string](flags, "type")),
			Name:            flagValue[string](flags, "name"),
			FromPath:        flagValue[string](flags, "from"),
			Purpose:         flagValue[string](flags, "purpose"),
			Origin:          flagValue[string](flags, "source"),
			License:         flagValue[string](flags, "license"),
			UpstreamVersion: flagValue[string](flags, "upstream-version"),
		})
	case "inspect":
		result, err = store.Inspect(ctx, id, flagValue[int](flags, "version"), instDir, stDir)
	case "update":
		result, err = store.Update(ctx, resources.UpdateOptions{
			ID:              id,
			FromPath:        flagValue[string](flags, "from"),
			IfVersion:       flagValue[int](flags, "if-version"),
			Purpose:         flagValue[string](flags, "purpose"),
			Origin:          flagValue[string](flags, "source"),
			License:         flagValue[string](flags, "license"),
			UpstreamVersion: flagValue[string](flags, "upstream-version"),
		})
	case "remove":
		if flagWasSet(flags, "if-version") && flagValue[int](flags, "if-version") < 1 {
			return invalid()
		}
		result, err = store.Remove(ctx, id, flagValue[bool](flags, "apply"), flagValue[int](flags, "if-version"), instDir, stDir)
	case "prune":
		result, err = store.Prune(ctx, flagValue[bool](flags, "apply"), flagValue[string](flags, "preview-digest"), instDir, stDir)
	}
	if err != nil {
		return fail(err)
	}
	return reportJSON(stdout, stderr, result)
}
