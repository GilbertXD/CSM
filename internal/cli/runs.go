package cli

import (
	"flag"
	"io"

	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/internal/workflow"
)

func listRuns(flags *flag.FlagSet, args []string, stdout, stderr io.Writer) int {
	if err := flags.Parse(args); err != nil {
		return commandError(stdout, stderr, "invalid_arguments", err.Error())
	}
	if flags.NArg() != 0 {
		return commandError(stdout, stderr, "invalid_arguments", "unexpected positional arguments. See csm runs list --help.")
	}
	limit := flagValue[int](flags, "limit")
	if limit < 0 {
		return commandError(stdout, stderr, "invalid_arguments", "--limit must be non-negative")
	}
	store, err := openStore(flags)
	if err != nil {
		return commandError(stdout, stderr, "state_dir", err.Error())
	}
	result, err := store.ListRuns(storage.ListRunsOptions{
		Status: workflow.Status(flagValue[string](flags, "status")),
		Limit:  limit,
	})
	if err != nil {
		return commandError(stdout, stderr, "storage_error", err.Error())
	}
	if !writeJSON(stdout, stderr, result) {
		return 1
	}
	return 0
}
