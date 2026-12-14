package cli

import (
	"context"
	"flag"
	"io"

	"github.com/GilbertXD/CSM/internal/instance"
	"github.com/GilbertXD/CSM/internal/resources"
)

func openResourceStore(flags *flag.FlagSet) (*resources.Store, error) {
	return resources.New(flagValue[string](flags, "resources-dir"))
}

func resolveScanRoots(flags *flag.FlagSet) (instancesDir, stateDir string) {
	instancesDir = flagValue[string](flags, "instances-dir")
	if instancesDir == "" {
		if d, err := instance.DefaultDir(); err == nil {
			instancesDir = d
		}
	}
	if d, _, err := resolveStateDir(flags); err == nil {
		stateDir = d
	}
	return instancesDir, stateDir
}

func (app application) runResources(ctx context.Context, action string, flags *flag.FlagSet, args []string, stdout, stderr io.Writer) int {
	invalid := func() int {
		return commandError(stdout, stderr, "invalid_arguments", "invalid resource command options. See csm resources "+action+" --help.")
	}
	fail := func(err error) int {
		return commandError(stdout, stderr, executorErrorCode(err, "resource_error"), err.Error())
	}

	switch action {
	case "list":
		if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
			return invalid()
		}
		store, err := openResourceStore(flags)
		if err != nil {
			return fail(err)
		}
		items, err := store.List(ctx, resources.Type(flagValue[string](flags, "type")), flagValue[string](flags, "query"))
		if err != nil {
			return fail(err)
		}
		return reportJSON(stdout, stderr, struct {
			ResourcesDir string               `json:"resources_dir"`
			Resources    []resources.ListItem `json:"resources"`
		}{ResourcesDir: store.Dir(), Resources: items})

	case "add":
		if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
			return invalid()
		}
		store, err := openResourceStore(flags)
		if err != nil {
			return fail(err)
		}
		res, err := store.Add(ctx, resources.AddOptions{
			Type:            resources.Type(flagValue[string](flags, "type")),
			Name:            flagValue[string](flags, "name"),
			FromPath:        flagValue[string](flags, "from"),
			Purpose:         flagValue[string](flags, "purpose"),
			Origin:          flagValue[string](flags, "source"),
			License:         flagValue[string](flags, "license"),
			UpstreamVersion: flagValue[string](flags, "upstream-version"),
		})
		if err != nil {
			return fail(err)
		}
		return reportJSON(stdout, stderr, res)

	case "inspect":
		id, err := parseNamedCommand(flags, args)
		if err != nil {
			return invalid()
		}
		store, err := openResourceStore(flags)
		if err != nil {
			return fail(err)
		}
		instDir, stDir := resolveScanRoots(flags)
		res, err := store.Inspect(ctx, id, flagValue[int](flags, "version"), instDir, stDir)
		if err != nil {
			return fail(err)
		}
		return reportJSON(stdout, stderr, res)

	case "update":
		id, err := parseNamedCommand(flags, args)
		if err != nil {
			return invalid()
		}
		store, err := openResourceStore(flags)
		if err != nil {
			return fail(err)
		}
		res, err := store.Update(ctx, resources.UpdateOptions{
			ID:              id,
			FromPath:        flagValue[string](flags, "from"),
			IfVersion:       flagValue[int](flags, "if-version"),
			Purpose:         flagValue[string](flags, "purpose"),
			Origin:          flagValue[string](flags, "source"),
			License:         flagValue[string](flags, "license"),
			UpstreamVersion: flagValue[string](flags, "upstream-version"),
		})
		if err != nil {
			return fail(err)
		}
		return reportJSON(stdout, stderr, res)

	case "remove":
		id, err := parseNamedCommand(flags, args)
		if err != nil {
			return invalid()
		}
		store, err := openResourceStore(flags)
		if err != nil {
			return fail(err)
		}
		instDir, stDir := resolveScanRoots(flags)
		res, err := store.Remove(ctx, id, flagValue[bool](flags, "apply"), flagValue[int](flags, "if-version"), instDir, stDir)
		if err != nil {
			return fail(err)
		}
		return reportJSON(stdout, stderr, res)

	case "prune":
		if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
			return invalid()
		}
		store, err := openResourceStore(flags)
		if err != nil {
			return fail(err)
		}
		instDir, stDir := resolveScanRoots(flags)
		res, err := store.Prune(ctx, flagValue[bool](flags, "apply"), flagValue[string](flags, "preview-digest"), instDir, stDir)
		if err != nil {
			return fail(err)
		}
		return reportJSON(stdout, stderr, res)

	default:
		return invalid()
	}
}
