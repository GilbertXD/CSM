package daphnis

import "github.com/GilbertXD/CSM/internal/executor"

// Only the structured terminal provider result can authorize a retry.
// Exit 4 is reserved for session lock conflicts.
func classifyTransportFailure(result *cliResultData, observed executor.ObservedExecution) *executor.ExecutionError {
	if result == nil || result.Status == "COMPLETED" || (observed.ExitCode == 4 || result.ExitCode == 4) ||
		observed.TimedOut || observed.Canceled || !executor.IsTransientUpstreamDiagnostic(result.Error) {
		return nil
	}
	return executor.TransientUpstreamError(result.Error)
}
