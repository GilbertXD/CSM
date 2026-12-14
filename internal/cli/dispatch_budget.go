package cli

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/GilbertXD/CSM/internal/dispatchbudget"
)

func resolveCommandDispatchBudget(flags *flag.FlagSet, defaultLedgerPath, scope string, includeSimulatedIfExplicit bool) (*dispatchbudget.Guard, error) {
	var maxTurns int
	var maxSet bool
	if flags != nil && flags.Lookup("max-live-turns") != nil && flagWasSet(flags, "max-live-turns") {
		maxTurns = flagValue[int](flags, "max-live-turns")
		if maxTurns < 0 {
			return nil, fmt.Errorf("--max-live-turns must be >= 0 (got %d)", maxTurns)
		}
		maxSet = true
	} else if raw := strings.TrimSpace(os.Getenv(dispatchbudget.EnvMaxLiveTurns)); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("invalid %s=%q: must be a non-negative integer", dispatchbudget.EnvMaxLiveTurns, raw)
		}
		maxTurns = n
		maxSet = true
	}

	var execSpec string
	var execSet bool
	if flags != nil && flags.Lookup("executor-max-turns") != nil && flagWasSet(flags, "executor-max-turns") {
		execSpec = strings.TrimSpace(flagValue[string](flags, "executor-max-turns"))
		execSet = true
	} else if raw := strings.TrimSpace(os.Getenv(dispatchbudget.EnvExecutorMaxTurns)); raw != "" {
		execSpec = raw
		execSet = true
	}
	perExec, err := dispatchbudget.ParseExecutorCaps(execSpec)
	if err != nil {
		return nil, err
	}

	var ledgerPath string
	var ledgerSet bool
	if flags != nil && flags.Lookup("budget-ledger") != nil && flagWasSet(flags, "budget-ledger") {
		ledgerPath = strings.TrimSpace(flagValue[string](flags, "budget-ledger"))
		ledgerSet = ledgerPath != ""
	} else if raw := strings.TrimSpace(os.Getenv(dispatchbudget.EnvBudgetLedger)); raw != "" {
		ledgerPath = raw
		ledgerSet = true
	}

	explicitCap := (maxSet && maxTurns > 0) || (execSet && len(perExec) > 0)
	if ledgerPath == "" && defaultLedgerPath != "" {
		if explicitCap {
			ledgerPath = defaultLedgerPath
		} else if _, statErr := os.Stat(defaultLedgerPath); statErr == nil {
			ledgerPath = defaultLedgerPath
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return nil, fmt.Errorf("inspect run dispatch budget ledger: %w", statErr)
		}
	}

	if maxTurns == 0 && len(perExec) == 0 && ledgerPath == "" {
		return nil, nil
	}

	includeSim := includeSimulatedIfExplicit && (explicitCap || ledgerSet || ledgerPath == defaultLedgerPath)
	if rawSim := strings.TrimSpace(os.Getenv(dispatchbudget.EnvIncludeSimulated)); rawSim == "1" || strings.EqualFold(rawSim, "true") {
		includeSim = true
	}

	return dispatchbudget.New(dispatchbudget.Config{
		LedgerPath:       ledgerPath,
		MaxTurns:         maxTurns,
		PerExecutorMax:   perExec,
		Scope:            scope,
		IncludeSimulated: includeSim,
	})
}
