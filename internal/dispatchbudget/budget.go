// Package dispatchbudget enforces hard, fail-closed dispatch-layer turn quotas
// across retries, rework, resumes, and multiple executors sharing a ledger.
package dispatchbudget

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
)

const (
	LedgerSchemaVersion = 1

	EnvMaxLiveTurns     = "CSM_MAX_LIVE_TURNS"
	EnvExecutorMaxTurns = "CSM_EXECUTOR_MAX_TURNS"
	EnvBudgetLedger     = "CSM_BUDGET_LEDGER"
	EnvIncludeSimulated = "CSM_BUDGET_INCLUDE_SIMULATED"
)

// Config defines a dispatch-layer budget policy.
type Config struct {
	LedgerPath       string
	MaxTurns         int
	PerExecutorMax   map[string]int
	Scope            string
	IncludeSimulated bool
}

// LedgerState is the persisted cross-process JSON ledger format.
type LedgerState struct {
	SchemaVersion  int             `json:"schema_version"`
	MaxTurns       int             `json:"max_turns,omitempty"`
	PerExecutorMax map[string]int  `json:"per_executor_max,omitempty"`
	UpdatedAt      string          `json:"updated_at"`
	Entries        []DispatchEntry `json:"entries"`
}

// DispatchEntry records a single dispatch reservation and its outcome.
// Unfinalized entries remain status="dispatched" with consumed=true so crashes
// conservatively count against the quota.
type DispatchEntry struct {
	ID          string `json:"id"`
	Executor    string `json:"executor"`
	Instance    string `json:"instance,omitempty"`
	StepID      string `json:"step_id,omitempty"`
	Scope       string `json:"scope,omitempty"`
	Status      string `json:"status"`
	Consumed    bool   `json:"consumed"`
	ExitCode    int    `json:"exit_code,omitempty"`
	FailureKind string `json:"failure_kind,omitempty"`
	ReservedAt  string `json:"reserved_at"`
	FinishedAt  string `json:"finished_at,omitempty"`
}

// DispatchRequest identifies an executor dispatch attempting to reserve a turn.
type DispatchRequest struct {
	Executor string
	Instance string
	StepID   string
	Scope    string
}

// Snapshot summarizes current consumption and effective caps.
type Snapshot struct {
	Scope              string         `json:"scope,omitempty"`
	LedgerPath         string         `json:"ledger_path,omitempty"`
	EffectiveMaxTurns  int            `json:"effective_max_turns,omitempty"`
	EffectivePerExec   map[string]int `json:"effective_per_executor_max,omitempty"`
	TotalConsumed      int            `json:"total_consumed"`
	ConsumedByExecutor map[string]int `json:"consumed_by_executor,omitempty"`
	UncertainCount     int            `json:"uncertain_count,omitempty"`
}

// ExceededError is returned when reserving a dispatch would exceed the global
// or per-executor hard cap.
type ExceededError struct {
	Scope    string // "global" or "executor"
	Executor string
	Used     int
	Limit    int
	Ledger   string
}

func (e *ExceededError) Error() string {
	target := "shared dispatch budget"
	if e.Scope == "executor" {
		target = fmt.Sprintf("executor %q dispatch budget", e.Executor)
	}
	if e.Ledger != "" {
		return fmt.Sprintf("%s exhausted (%d/%d consumed; ledger=%s): blocking dispatch before launch", target, e.Used, e.Limit, e.Ledger)
	}
	return fmt.Sprintf("%s exhausted (%d/%d consumed): blocking dispatch before launch", target, e.Used, e.Limit)
}

// Guard enforces dispatch budgets either in-memory or against a locked ledger file.
type Guard struct {
	// Bind runs after durable reservation and before control returns to
	// the launcher. Set once before sharing the guard.
	Bind             func(step, id string) error
	mu               sync.Mutex
	ledgerPath       string
	seenLedger       bool
	maxTurns         int
	perExecutorMax   map[string]int
	scope            string
	includeSimulated bool
	memState         LedgerState
}

// Lease represents an active reserved dispatch slot.
type Lease struct {
	guard    *Guard
	entry    DispatchEntry
	finished bool
	mu       sync.Mutex
}

// ParseExecutorCaps parses comma-separated "executor=N" pairs.
func ParseExecutorCaps(spec string) (map[string]int, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil, nil
	}
	out := make(map[string]int)
	for _, raw := range strings.Split(spec, ",") {
		part := strings.TrimSpace(raw)
		if part == "" {
			return nil, fmt.Errorf("invalid executor budget cap %q: empty entry", spec)
		}
		name, valStr, ok := strings.Cut(part, "=")
		if !ok {
			return nil, fmt.Errorf("invalid executor budget cap %q: expected name=N", part)
		}
		name = strings.ToLower(strings.TrimSpace(name))
		valStr = strings.TrimSpace(valStr)
		if name == "" {
			return nil, fmt.Errorf("invalid executor budget cap %q: missing executor name", part)
		}
		if _, dup := out[name]; dup {
			return nil, fmt.Errorf("duplicate executor budget cap for %q", name)
		}
		n, err := strconv.Atoi(valStr)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("invalid executor budget cap for %q: %q must be a positive integer", name, valStr)
		}
		out[name] = n
	}
	return out, nil
}

// New validates cfg and creates a Guard. Returns (nil, nil) when no cap and no
// ledger path are configured.
func New(cfg Config) (*Guard, error) {
	if cfg.MaxTurns < 0 {
		return nil, fmt.Errorf("max live turns must be >= 0 (got %d)", cfg.MaxTurns)
	}
	var perExec map[string]int
	if len(cfg.PerExecutorMax) > 0 {
		perExec = make(map[string]int, len(cfg.PerExecutorMax))
		for rawName, limit := range cfg.PerExecutorMax {
			name := strings.ToLower(strings.TrimSpace(rawName))
			if name == "" {
				return nil, errors.New("per-executor budget cap requires a non-empty executor name")
			}
			if limit <= 0 {
				return nil, fmt.Errorf("per-executor budget cap for %q must be > 0 (got %d)", name, limit)
			}
			if _, exists := perExec[name]; exists {
				return nil, fmt.Errorf("duplicate executor budget cap for %q", name)
			}
			perExec[name] = limit
		}
	}
	ledgerPath := strings.TrimSpace(cfg.LedgerPath)
	if ledgerPath != "" {
		abs, err := filepath.Abs(ledgerPath)
		if err != nil {
			return nil, fmt.Errorf("resolve budget ledger path: %w", err)
		}
		ledgerPath = abs
	}
	if cfg.MaxTurns == 0 && len(perExec) == 0 && ledgerPath == "" {
		return nil, nil
	}
	g := &Guard{
		ledgerPath:       ledgerPath,
		maxTurns:         cfg.MaxTurns,
		perExecutorMax:   perExec,
		scope:            strings.TrimSpace(cfg.Scope),
		includeSimulated: cfg.IncludeSimulated,
		memState: LedgerState{
			SchemaVersion:  LedgerSchemaVersion,
			MaxTurns:       cfg.MaxTurns,
			PerExecutorMax: maps.Clone(perExec),
		},
	}
	// If an existing ledger file already exists, validate it eagerly so corrupt
	// ledgers fail closed immediately rather than silently continuing.
	if ledgerPath != "" {
		if _, err := os.Lstat(ledgerPath); err == nil {
			g.seenLedger = true
			if _, err := g.Snapshot(); err != nil {
				return nil, err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("inspect budget ledger: %w", err)
		}
	}
	return g, nil
}

// FromEnv constructs a Guard from CSM_* environment variables if any are set.
// Returns (nil, nil) when none are set; returns an error if any are malformed.
func FromEnv() (*Guard, error) {
	rawMax := strings.TrimSpace(os.Getenv(EnvMaxLiveTurns))
	rawExec := strings.TrimSpace(os.Getenv(EnvExecutorMaxTurns))
	rawLedger := strings.TrimSpace(os.Getenv(EnvBudgetLedger))
	rawSim := strings.TrimSpace(os.Getenv(EnvIncludeSimulated))
	if rawMax == "" && rawExec == "" && rawLedger == "" {
		return nil, nil
	}
	var maxTurns int
	if rawMax != "" {
		n, err := strconv.Atoi(rawMax)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("invalid %s=%q: must be a non-negative integer", EnvMaxLiveTurns, rawMax)
		}
		maxTurns = n
	}
	perExec, err := ParseExecutorCaps(rawExec)
	if err != nil {
		return nil, fmt.Errorf("invalid %s: %w", EnvExecutorMaxTurns, err)
	}
	includeSim := rawSim == "1" || strings.EqualFold(rawSim, "true")
	return New(Config{
		LedgerPath:       rawLedger,
		MaxTurns:         maxTurns,
		PerExecutorMax:   perExec,
		Scope:            "env",
		IncludeSimulated: includeSim,
	})
}

func (g *Guard) IncludeSimulated() bool { return g != nil && g.includeSimulated }
func (g *Guard) LedgerPath() string     { return g.ledgerPath }

type ctxKey struct{}

// WithGuard attaches a Guard to ctx so all downstream plugin and executor
// dispatches share the same quota enforcement.
func WithGuard(ctx context.Context, g *Guard) context.Context {
	if g == nil {
		return ctx
	}
	return context.WithValue(ctx, ctxKey{}, g)
}

// FromContext retrieves the Guard attached to ctx, if any.
func FromContext(ctx context.Context) *Guard {
	if ctx == nil {
		return nil
	}
	g, _ := ctx.Value(ctxKey{}).(*Guard)
	return g
}

// Reserve atomically checks effective caps and persists a "dispatched" entry
// BEFORE the target process is spawned.
func (g *Guard) Reserve(req DispatchRequest) (*Lease, error) {
	if g == nil {
		return nil, nil
	}
	execName := strings.ToLower(strings.TrimSpace(req.Executor))
	if execName == "" {
		return nil, errors.New("dispatch budget reservation requires an executor name")
	}
	scope := strings.TrimSpace(req.Scope)
	if scope == "" {
		scope = g.scope
	}
	entry := DispatchEntry{
		ID: newEntryID(), Executor: execName, Instance: strings.TrimSpace(req.Instance),
		StepID: strings.TrimSpace(req.StepID), Scope: scope, Status: "dispatched",
		Consumed: true, ReservedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	err := g.withLockedState(true, func(state *LedgerState) error {
		effMax, effPerExec := g.effectiveCaps(state)
		total, byExec, _ := countConsumed(state.Entries)
		if effMax > 0 && total >= effMax {
			return &ExceededError{
				Scope:    "global",
				Executor: execName,
				Used:     total,
				Limit:    effMax,
				Ledger:   g.ledgerPath,
			}
		}
		if capExec := effPerExec[execName]; capExec > 0 && byExec[execName] >= capExec {
			return &ExceededError{
				Scope:    "executor",
				Executor: execName,
				Used:     byExec[execName],
				Limit:    capExec,
				Ledger:   g.ledgerPath,
			}
		}
		state.SchemaVersion = LedgerSchemaVersion
		state.MaxTurns = effMax
		if len(effPerExec) > 0 {
			state.PerExecutorMax = effPerExec
		}
		state.UpdatedAt = entry.ReservedAt
		state.Entries = append(state.Entries, entry)
		return nil
	})
	if err != nil {
		return nil, err
	}
	lease := &Lease{guard: g, entry: entry}
	if g.Bind != nil {
		if err := g.Bind(req.StepID, entry.ID); err != nil {
			return nil, errors.Join(err, lease.ReleaseStartFailed("binding_failed"))
		}
	}
	return lease, nil
}

// Reservation identifies a charge persisted with a run attempt. Published
// results must never be backed by a refunded pre-launch reservation.
type Reservation struct {
	Step, Executor  string
	RequireConsumed bool
}

// CheckReservations detects rollback or replacement even if unrelated
// charges in the same shared ledger hide the missing turns.
func (g *Guard) CheckReservations(steps map[string]Reservation) error {
	if len(steps) == 0 {
		return nil
	}
	return g.withLockedState(false, func(state *LedgerState) error {
		pending := maps.Clone(steps)
		for _, entry := range state.Entries {
			if want, ok := pending[entry.ID]; ok && entry.Scope == g.scope && want.Step == entry.StepID &&
				want.Executor == entry.Executor && (!want.RequireConsumed || entry.Consumed) {
				delete(pending, entry.ID)
			}
		}
		if len(pending) != 0 {
			return errors.New("bound dispatch reservation missing or changed")
		}
		return nil
	})
}

// Snapshot returns current consumption and effective caps without mutating state.
func (g *Guard) Snapshot() (Snapshot, error) {
	if g == nil {
		return Snapshot{}, nil
	}
	var snap Snapshot
	err := g.withLockedState(false, func(state *LedgerState) error {
		effMax, effPerExec := g.effectiveCaps(state)
		total, byExec, uncertain := countConsumed(state.Entries)
		scope := "process"
		if g.ledgerPath != "" {
			scope = "ledger"
		}
		snap = Snapshot{
			Scope:              scope,
			LedgerPath:         g.ledgerPath,
			EffectiveMaxTurns:  effMax,
			EffectivePerExec:   effPerExec,
			TotalConsumed:      total,
			ConsumedByExecutor: byExec,
			UncertainCount:     uncertain,
		}
		return nil
	})
	return snap, err
}

// Finalize records the terminal status of a launched dispatch. The turn remains
// permanently consumed.
func (l *Lease) Finalize(status string, exitCode int, failureKind string) error {
	if status == "" {
		status = "completed"
	}
	return l.finish(status, exitCode, failureKind, true)
}

// ReleaseStartFailed releases a reservation only if no executor was launched.
func (l *Lease) ReleaseStartFailed(reason string) error {
	return l.finish("start_failed", 0, reason, false)
}

func (l *Lease) finish(status string, exitCode int, kind string, consumed bool) error {
	if l == nil || l.guard == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.finished {
		return nil
	}
	err := l.guard.withLockedState(true, func(state *LedgerState) error {
		for i, entry := range state.Entries {
			if entry.ID != l.entry.ID {
				continue
			}
			if entry != l.entry {
				return errors.New("dispatch reservation changed before completion")
			}
			entry.Status, entry.Consumed, entry.ExitCode, entry.FailureKind = status, consumed, exitCode, kind
			entry.FinishedAt = time.Now().UTC().Format(time.RFC3339Nano)
			state.Entries[i], state.UpdatedAt = entry, entry.FinishedAt
			return nil
		}
		return errors.New("dispatch reservation missing at completion")
	})
	l.finished = err == nil
	return err
}

// Complete records what happened after launch for both plugin and builtin
// executors. An accounting error cannot authorize a second execution.
func (l *Lease) Complete(result *executor.ExecuteResult, execErr error) error {
	outcome, kind := result.Outcome, result.FailureKind
	var failure *executor.ExecutionError
	if errors.As(execErr, &failure) {
		outcome, kind = failure.Outcome, failure.Kind
	}
	if outcome == "" && (execErr != nil || !result.OK) {
		outcome = executor.OutcomeFailed
	}
	if err := l.Finalize(string(outcome), result.Observed.ExitCode, string(kind)); err != nil {
		result.OK, result.Retryable = false, false
		result.Outcome, result.FailureKind = executor.OutcomeFailed, executor.FailureEnvError
		result.FailureMessage = "could not finalize dispatch budget after launch: " + err.Error()
		return &executor.ExecutionError{Kind: result.FailureKind, Outcome: result.Outcome, Message: result.FailureMessage, Cause: errors.Join(err, execErr)}
	}
	return execErr
}

func (g *Guard) effectiveCaps(state *LedgerState) (int, map[string]int) {
	// Both sources have already rejected duplicate and non-canonical keys.
	caps := maps.Clone(g.perExecutorMax)
	if caps == nil && len(state.PerExecutorMax) > 0 {
		caps = make(map[string]int, len(state.PerExecutorMax))
	}
	for name, limit := range state.PerExecutorMax {
		caps[name] = minPositive(caps[name], limit)
	}
	return minPositive(g.maxTurns, state.MaxTurns), caps
}

func minPositive(a, b int) int {
	switch {
	case a > 0 && b > 0:
		if a < b {
			return a
		}
		return b
	case a > 0:
		return a
	case b > 0:
		return b
	default:
		return 0
	}
}

func countConsumed(entries []DispatchEntry) (total int, byExec map[string]int, uncertain int) {
	byExec = make(map[string]int)
	for _, e := range entries {
		// Conservatively count any entry unless explicitly marked non-consumed
		// after a verified pre-launch start failure.
		consumed := e.Consumed || e.Status == "dispatched" || e.Status == ""
		if !consumed {
			continue
		}
		total++
		name := strings.ToLower(strings.TrimSpace(e.Executor))
		if name != "" {
			byExec[name]++
		}
		if e.Status == "dispatched" || e.Status == "" {
			uncertain++
		}
	}
	return total, byExec, uncertain
}

func (g *Guard) withLockedState(write bool, fn func(state *LedgerState) error) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.ledgerPath == "" {
		return fn(&g.memState)
	}
	dir := filepath.Dir(g.ledgerPath)
	if write {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create budget ledger directory: %w", err)
		}
	} else if !g.seenLedger {
		if _, err := os.Lstat(g.ledgerPath); errors.Is(err, os.ErrNotExist) {
			empty := LedgerState{SchemaVersion: LedgerSchemaVersion}
			return fn(&empty)
		}
	}
	lockPath := g.ledgerPath + ".lock"
	lockFile, err := openLedgerFile(lockPath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		return fmt.Errorf("open budget ledger lock: %w", err)
	}
	defer lockFile.Close()
	for {
		err = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("lock budget ledger: %w", err)
	}
	defer syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)

	state, err := readLedgerFile(g.ledgerPath)
	switch {
	case errors.Is(err, os.ErrNotExist) && !g.seenLedger:
		state = LedgerState{SchemaVersion: LedgerSchemaVersion}
	case err != nil:
		return err
	default:
		g.seenLedger = true
	}
	if err := fn(&state); err != nil {
		return err
	}
	if !write {
		return nil
	}
	if err := writeLedgerFileAtomic(g.ledgerPath, state); err != nil {
		return err
	}
	g.seenLedger = true
	return nil
}

func openLedgerFile(path string, flags int) (*os.File, error) {
	file, err := os.OpenFile(path, flags|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || !ok || stat.Nlink != 1 {
		file.Close()
		return nil, errors.New("budget ledger and lock must be single-link regular files")
	}
	return file, nil
}

func readLedgerFile(path string) (LedgerState, error) {
	file, err := openLedgerFile(path, os.O_RDONLY)
	if err != nil {
		return LedgerState{}, fmt.Errorf("open budget ledger: %w", err)
	}
	defer file.Close()
	data, err := io.ReadAll(file)
	if err != nil {
		return LedgerState{}, fmt.Errorf("read budget ledger %s: %w", path, err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return LedgerState{}, fmt.Errorf("budget ledger %s is empty/corrupt", path)
	}
	var state LedgerState
	if err := jsonv2.Unmarshal(data, &state, jsonv2.RejectUnknownMembers(true)); err != nil {
		return LedgerState{}, fmt.Errorf("parse budget ledger %s: %w", path, err)
	}
	if err := state.validate(); err != nil {
		return LedgerState{}, fmt.Errorf("invalid budget ledger %s: %w", path, err)
	}
	return state, nil
}

// A missing consumed flag must not turn an incomplete record into a free dispatch.
func (e *DispatchEntry) UnmarshalJSON(data []byte) error {
	type wire DispatchEntry
	var row struct {
		wire
		Counted *bool `json:"consumed"`
	}
	if err := jsonv2.Unmarshal(data, &row, jsonv2.RejectUnknownMembers(true)); err != nil {
		return err
	}
	if row.Counted == nil {
		return errors.New("missing consumed flag")
	}
	*e = DispatchEntry(row.wire)
	e.Consumed = *row.Counted
	return nil
}

func (s LedgerState) validate() error {
	if s.SchemaVersion != LedgerSchemaVersion || s.MaxTurns < 0 || s.Entries == nil {
		return errors.New("invalid schema, entries or turn cap")
	}
	if _, err := time.Parse(time.RFC3339Nano, s.UpdatedAt); err != nil {
		return errors.New("invalid update timestamp")
	}
	validName := func(name string) bool { return name != "" && name == strings.ToLower(strings.TrimSpace(name)) }
	for name, cap := range s.PerExecutorMax {
		if !validName(name) || cap <= 0 {
			return errors.New("invalid executor cap")
		}
	}
	seen := make(map[string]bool, len(s.Entries))
	for i, e := range s.Entries {
		if strings.TrimSpace(e.ID) == "" || seen[e.ID] || !validName(e.Executor) {
			return fmt.Errorf("invalid identity at entry %d", i)
		}
		seen[e.ID] = true
		if _, err := time.Parse(time.RFC3339Nano, e.ReservedAt); err != nil {
			return fmt.Errorf("invalid reservation timestamp at entry %d", i)
		}
		switch e.Status {
		case "dispatched":
			if !e.Consumed || e.FinishedAt != "" {
				return fmt.Errorf("invalid reservation at entry %d", i)
			}
			continue
		case "start_failed", "completed", "blocked", "failed", "timed_out", "idle_timed_out", "canceled", "paused_limit", "invalid_result", "policy_unsupported":
		default:
			return fmt.Errorf("unknown status at entry %d", i)
		}
		if _, err := time.Parse(time.RFC3339Nano, e.FinishedAt); err != nil || e.Consumed != (e.Status != "start_failed") {
			return fmt.Errorf("inconsistent completion at entry %d", i)
		}
	}
	return nil
}

func writeLedgerFileAtomic(path string, state LedgerState) error {
	if err := state.validate(); err != nil {
		return err
	}
	payload, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("encode budget ledger: %w", err)
	}
	payload = append(payload, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(path), ".dispatch-budget-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp budget ledger: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("replace budget ledger: %w", err)
	}
	cleanup = false
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func newEntryID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("disp-%d", time.Now().UnixNano())
	}
	return "disp-" + hex.EncodeToString(b[:])
}

// ReservationFailure keeps an exhausted quota distinct from a ledger or
// persistence fault. No executor has started in either case.
func ReservationFailure(err error) *executor.ExecutionError {
	failure := &executor.ExecutionError{
		Outcome: executor.OutcomeBlocked, Kind: executor.FailureEnvError,
		Message: err.Error(), Cause: err, ReplaySafe: true,
	}
	var exhausted *ExceededError
	if errors.As(err, &exhausted) {
		failure.Kind = executor.FailureRequestBudget
	}
	return failure
}

// WrapExecutor enforces a Guard around any non-plugin executor.Executor (such
// as builtin simulated executors used in workflow tests). Plugin executors
// enforce the guard natively right before cmd.Start().
func WrapExecutor(ex executor.Executor, guard *Guard, instanceName string) executor.Executor {
	if ex == nil || guard == nil {
		return ex
	}
	return &guardedExecutor{inner: ex, guard: guard, instanceName: instanceName}
}

type guardedExecutor struct {
	inner        executor.Executor
	guard        *Guard
	instanceName string
}

func (g *guardedExecutor) Name() string                        { return g.inner.Name() }
func (g *guardedExecutor) Capabilities() executor.Capabilities { return g.inner.Capabilities() }
func (g *guardedExecutor) Preflight(ctx context.Context, req executor.PreflightRequest) error {
	return g.inner.Preflight(ctx, req)
}

func (g *guardedExecutor) Execute(ctx context.Context, req executor.ExecuteRequest) (executor.ExecuteResult, error) {
	lease, err := g.guard.Reserve(DispatchRequest{
		Executor: g.inner.Name(),
		Instance: g.instanceName,
		StepID:   req.StepID,
	})
	if err != nil {
		failure := ReservationFailure(err)
		return executor.ExecuteResult{
			OK:             false,
			Executor:       g.inner.Name(),
			Outcome:        failure.Outcome,
			FailureKind:    failure.Kind,
			FailureMessage: failure.Message,
			Retryable:      false,
			Observed:       executor.ObservedExecution{StepID: req.StepID, ExitCode: -1},
		}, failure
	}
	res, execErr := g.inner.Execute(ctx, req)
	execErr = lease.Complete(&res, execErr)
	return res, execErr
}

// Config returns the effective policy for binding future processes to this ledger.
func (g *Guard) Config() Config {
	return Config{LedgerPath: g.ledgerPath, MaxTurns: g.maxTurns, PerExecutorMax: maps.Clone(g.perExecutorMax), Scope: g.scope, IncludeSimulated: g.includeSimulated}
}

// UnboundStep verifies the pre-dispatch window. A crash between writing the
// ledger and binding its ID to the Run leaves ambiguous, consumed evidence.
func (g *Guard) UnboundStep(step string) error {
	return g.withLockedState(false, func(state *LedgerState) error {
		for _, entry := range state.Entries {
			if entry.Scope == g.scope && entry.StepID == step && entry.Consumed {
				return errors.New("unbound dispatch reservation")
			}
		}
		return nil
	})
}
