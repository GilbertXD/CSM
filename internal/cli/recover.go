package cli

import (
	"github.com/GilbertXD/CSM/internal/executor/pluginhost"
	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/internal/workflow"
)

func (app application) clearTaskAuth(store *storage.Store, run workflow.RunRequest, envID string) error {
	record, ok := app.pluginRecords[run.ExecutorSelection.Builder]
	if !ok || record.ManifestSHA256 != run.BuilderPlugin.ManifestSHA256 {
		return nil
	}
	scope := run.ExecutorSelection.BuilderInstance
	if scope == "" {
		scope = run.ExecutorSelection.Builder
	}
	dir, err := store.RunDir(run.RunID)
	if err != nil {
		return err
	}
	return pluginhost.ClearAbandonedAuth(dir, scope, envID, pluginhost.SessionAuthFiles(record.Manifest))
}
