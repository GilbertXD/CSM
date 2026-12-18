# Executor Capabilities & Resource Management — Verification Report (A0–A10)

> **Archived**　Historical verification record. Release labels, paths, budgets and results describe the recorded checkpoints only. See the [current guides](../../README.md).

2026-12-14 · `feature/orchestration`

**The current release is documented in [section 7](#7-a10-release-verification).** Sections 1–6 record earlier versions. Their installation paths, feature assessments, turn budgets and limitations describe the respective checkpoints.

---

## 1. Executive Summary

All stages **A0–A8** of [`docs/archive/plans/executor-capabilities-resource-plan.md`](../plans/executor-capabilities-resource-plan.md) plus the **A9 Closure Stage (P0 + P1)** addressing all 5 post-A8 findings have been completed and verified:

1. **Daily `PATH` CLI & Installed Skills Upgraded (Finding #1 / P0)**:
   - Upgraded `/Users/hiya/go/bin/csm` via `go install ./cmd/csm` (`resources_schema_version: 1`, `task_plan_storage_schema_version: 14`, `skill_protocol_version: m01.5`). Bare `csm resources list` and `csm executors audit` now work directly from `PATH`.
   - Synced all three skills (`csm`, `csm-expand`, `csm-maintain`) and `monitor/dist` to `~/.gemini/config/plugins/csm/` (`diff -rq` empty against repo).
2. **Default Configuration & Default Verified Instances Delivered (Finding #2 / P0)**:
   - Added verified non-secret default executor configs for `pi` and `hermes` (`provider: deepseek`, `default_model: deepseek-flash`) to `~/.csm/config.json` (no secrets).
   - Bare zero-flag `csm executors audit codex`, `csm executors audit pi`, and `csm executors audit hermes` all resolve cleanly with `contract_ok: true`, `basic_usable: true`, `audit_status: audited` (no longer `stale`).
   - Created verified default Instances in `~/.csm/instances`: **`codex-default`**, **`pi-default`**, and **`hermes-default`** (all `valid: true`).
3. **Extended Usage Persistence & Cost Closure Completed (Finding #3 / P0)**:
   - Closed the full `UsageDetail` persistence chain across `pluginhost.Execute` (`DescribeCapabilitiesParams{CLIVersion, AuthMode}` fix + `FetchUsageDetail`), `workflow.UsageDetail`, `roleadapter.BuilderAdapter`, `storage.RecordStepUsage`/`SummarizeRunUsage`, `cli/usage_report.go`, and `usage.EstimateCost`.
   - Added partial-component cost protection in `internal/usage/cost.go`: whenever a matched rate rule prices `cache_write > 0` and an attempt's `cache_write_tokens` is `unknown`, `known_subtotal` is reported while `estimated_total` remains `null` (`incomplete_reason: "unknown_priced_components"`) so partial estimates are never mistaken for complete upstream invoices.
   - Live-proven on `pi-default` (`t10-usage-detail-live`): persisted `cache_write_tokens: 0`, `provider_requests: 3` (`model_turns`), `provider: deepseek`, `model: deepseek-flash`, exact rule match `pi-deepseek-flash-exact`, and exact decimal cost `0.00078918 USD`.
4. **Hard Live-Turn Budget Guard & Honest Codex Turn Ledger Reconciliation (Finding #4 / P0)**:
   - Reconciled the A7 report contradiction honestly: during A7, `codex` consumed **5 live turns against a 4-turn cap (+1 over budget)** because `a7-real-codex-single` triggered CSM's automatic single-builder protocol retry (`step-001-codex` + `step-002-codex`) on the `Output.Structured` bug. See Section 3.1 for the full attempt-by-attempt ledger.
   - Added fail-closed hard budget enforcement (`--max-live-turns` and locked persistent `--budget-ledger`) to `skills/csm-expand/scripts/onboard.py`, with Python unit tests (`packaging/test_onboard_budget.py`) and a live fail-closed test blocking an over-budget `codex` attempt (`reason: "live_turn_budget_exceeded"`) **before** invoking `csm`.
5. **Codex `0.3.1` Live Re-Verification, Publication & T10 Independent-Host Blind Test (Finding #5 / P1)**:
   - Re-verified fixed **`codex` `0.3.1`** (`Output.Structured` populated when `OutputSchema` is present) under hard `--max-live-turns 2` (2/2 turns, G1–G8 all passed), published to `~/.csm/plugins`, and verified end-to-end in 1 turn with real Skill + real controlled stdio MCP (`t10-blind-codex`, commit `a3ed848f1b8d`, zero protocol retries).
   - Executed a full **T10 independent-host blind test** using only bare `PATH` `csm`, default `~/.csm/plugins`, default `~/.csm/instances` (`pi-default` and `codex-default`), and an empty resource store (Section 4).

---

## 2. Architecture & Code Summary (A0–A9)

- **A0 & A1 (Three-Layer Audit & `.audits/` Store)**: `internal/executor/audit/{catalog.go,evaluate.go,baseline_failure_test.go}`, `internal/executor/pluginhost/{audits.go,audits_test.go,store.go}`, `internal/cli/{audit.go,audit_test.go,executors.go,commands.go,brief.go}`. Enforces 17-capability catalog (`csm-cap-catalog-v1`), anti-forgery rules, per-task/subtype admission (`AdmitTask`), read-only `csm executors audit`, and `--bind-existing-verification` for attaching post-live evidence to existing valid live bindings.
- **A2 (Onboarding Automation & Hard Budget Guard)**: `skills/csm-expand/scripts/onboard.py`, `packaging/test_onboard_budget.py`, `skills/{csm,csm-expand,csm-maintain}/SKILL.md`, `README.md`, `internal/cli/skills_consistency_test.go`.
- **A3 (User-Level Resource Store)**: `internal/resources/{store.go,store_test.go}`, `internal/cli/{resources.go,resources_test.go,help.go}`. Content-addressed `objects/<sha256>`, empty-store no-dir guarantee, optimistic lock `--if-version`, symlink/hardlink/MCP-credential rejection, reference scanning, preview-digest `remove`/`prune`.
- **A4 (Plan v2 Task-Level Resource Assembly)**: `internal/workflow/taskplan.go`, `internal/storage/{taskplan.go,list.go}`, `internal/cli/{resource_assembly.go,resource_assembly_test.go,plan.go,plan_resume.go}`. Plan v1 rejects `resource_refs`; Plan v2 persists schema 15 (dual-read 14/15; Eino graph version `csm-task-plan-v1` unchanged); pinned per-task snapshots survive global updates/removals.
- **A5 & A9-P0 (CEPP Extensions, Persisted `UsageDetail` & Decimal Cost Engine)**: `sdk/go/cepp/{types.go,extensions.go,extensions_test.go}`, `sdk/go/plugin/serve.go`, `internal/executor/{types.go,pluginhost/usage_ext.go,pluginhost/usage_ext_test.go,pluginhost/execute.go}`, `internal/workflow/{types.go,state.go}`, `internal/roleadapter/builder.go`, `internal/storage/usage.go`, `internal/usage/{usage.go,cost.go,usage_test.go}`, `internal/cli/{usage_report.go,usage_report_test.go,runs.go,plan.go}`, `skills/csm/scripts/estimate.py`, `packaging/test_estimate.py`, `monitor/{state.mjs,monitor.test.mjs,dist/}`.

---

## 3. Complete Live Turn Ledger & Executor Audit Matrix

### 3.1 Reconciled Live Turn Ledger (A7 + A9 — Honest Full Accounting)

| Stage | Executor | Work / Run ID | Authorized Cap | Actual Live Turns | Outcome & Notes |
|---|---|---|---|---|---|
| A7 | `pi` (`0.3.0`) | `work-live/pi` | 4 | 0 billable (HTTP 401 `xiaomi`) | Rejected immediately at auth (`Invalid API Key`). |
| A7 | `pi` (`0.3.0`) | `work-live2/pi` | 4 | 2 | **PASS G1–G8** (`deepseek/deepseek-flash`, host Seatbelt). |
| A7 | `pi` (`0.3.0`) | `a7-real-plan-v2` | 4 | 2 (total A7: **4 / 4**) | **PASS** Plan v2 T05+T06 real Skill + real stdio MCP. |
| A7 | `hermes` (`0.3.0`) | `work-live/hermes`, `work-live2/hermes` | 2 | 0 billable | Blocked locally before LLM call (Seatbelt `AF_UNIX`, then `--safe-mode` + `-s` `invalid_params`). |
| A7 | `hermes` (`0.3.0`) | `work-live3/hermes` | 2 | 2 (total A7: **2 / 2**) | **PASS G1–G8** (`deepseek/deepseek-flash`, `sandbox_owner: configuration`). |
| A7 | `codex` (`0.3.0`) | `work-live/codex` | 4 | 1 | Nested macOS `sandbox-exec` collision (completed 0 files). |
| A7 | `codex` (`0.3.0`) | `work-live2/codex` | 4 | 2 | **PASS G1–G8** (`sandbox_owner: host`). |
| A7 | `codex` (`0.3.0`) | `a7-real-codex-single` | 4 | 2 (total A7: **5 / 4 — EXCEEDED BY 1**) | Caught `Output.Structured` bug; single-builder auto-retried once before stopping. **Corrected contradiction from earlier A7 summary.** |
| A9 | `codex` (`0.3.1`) | `work-codex-0.3.1` | 2 (hard-enforced) | **2 / 2** | **PASS G1–G8** via `onboard.py accept --max-live-turns 2 --budget-ledger`. Follow-up over-budget call blocked fail-closed (`live_turn_budget_exceeded`). |
| A9 | `pi` (`0.3.0`) | `t10-blind-plan` + `t10-usage-detail-live` | T10 blind test | 2 + 1 = 3 | **PASS** T10 blind Plan v2 + live persisted `UsageDetail` proof. |
| A9 | `codex` (`0.3.1`) | `t10-blind-codex` | T10 blind test | 1 | **PASS** 1-turn single-builder `Output.Structured` + real Skill + real stdio MCP. |

### 3.2 Published Plugins (`~/.csm/plugins`), Default Instances (`~/.csm/instances`) & Audit Matrix

All three executors pass zero-flag `csm plugins verify <name>`, `csm executors check <name>`, and `csm executors audit <name>`:

| Executor | Plugin Version & Entry SHA-256 | Default Instance | Sandbox Owner | Contract G1–G8 | `basic_usable` | Verified Caps | Unimplemented / Restricted | Remaining Honest `UNKNOWN` |
|---|---|---|---|---|---|---|---|---|
| **`codex`** | `0.3.1` (`6bec60f46e6a`) | `codex-default` | `host` (Seatbelt) | PASS (`live_auth_verified`) | `true` | **12** (incl. `output_schema`, `managed_skills`, `managed_mcp/stdio`, `session_resume`, `usage_accounting`) | `unimplemented: [managed_rules]` | `model_discovery`, `managed_mcp` (`http` subtype only; `stdio` is `VERIFIED`) |
| **`pi`** | `0.3.0` (`cd606d3da423`) | `pi-default` | `host` (Seatbelt) | PASS (`live_auth_verified`) | `true` | **11** (incl. `system_instruction`, `managed_skills`, `managed_mcp/stdio`, `session_resume`, `usage_accounting`) | none | `managed_mcp` (`http` subtype only; `stdio` is `VERIFIED`), `paused_limit` |
| **`hermes`** | `0.3.0` (`e1be07c9d18c`) | `hermes-default` | `configuration` | PASS (`live_auth_verified`) | `true` | **8** (incl. `managed_skills`, `session_resume`) | `restricted: [managed_mcp]` | `model_discovery`, `usage_accounting`, `paused_limit` |

Notice how `csm-expand`'s anti-forgery design works as intended: all three executors honestly report `completeness_audit.status = "basic_usable_incomplete"` (never falsely claiming 100% completeness while `http` MCP, `paused_limit`, `model_discovery`, or `managed_rules` remain unverified/unimplemented), while `AdmitTask` cleanly admits tasks whose requested capabilities and subtypes are `VERIFIED` and blocks tasks requiring unverified subtypes (e.g. `http` MCP).

---

## 4. T10 Independent-Host Blind Test Record (Verbatim Verification Evidence)

Executed from a fresh scratch host (`$A9/t10-blind`) using **only bare `PATH` `csm` (`/Users/hiya/go/bin/csm`)**, default `~/.csm/plugins`, default `~/.csm/instances`, and a brand-new empty resource store (`$T10/resources`):

1. **Blind Discovery & Empty Resource Store**:
   - `csm version` → `resources_schema_version: 1`, `executors: ["codex", "fake", "hermes", "pi"]`.
   - `csm instances list` → `["codex-default", "hermes-default", "pi-default"]`.
   - `csm resources list --resources-dir "$T10/resources"` → `{"resources": []}` and verified `$T10/resources` directory was **not created**.
2. **Real Resources Registered (`csm resources add`)**:
   - `skill/blind-verify-skill@1` (`SKILL.md`: `T10_SKMAIN_0F828ED78378`, `references/companion.md`: `T10_SKREF_B748B03F3789`).
   - `skill/blind-codex-skill@1` (`SKILL.md`: `T10_CXMAIN_3287F26AE8E7`, `references/companion.md`: `T10_CXREF_F19B4FB4F254`).
   - `mcp/blind-verify-mcp@1` (controlled local Python JSON-RPC 2.0 stdio MCP server exposing `get_secret_marker` → `MCP_RESULT:T10_MCPMK_08B22DCA87D8`, logging every JSON-RPC call to `$TMPDIR/mcp-invocation-trace.jsonl`).
3. **Plan v2 Shared-Instance Isolation (`t10-blind-plan`, shared default `pi-default`)**:
   - `csm run --run-id t10-blind-plan --plan "$T10/plan-v2.json" --workspace "$T10/repo" --state-dir "$T10/runs" --resources-dir "$T10/resources" --verify-spec "$T10/checks.json"` → paused at `review_required` (exit `10`, integrated commit `49cb3744dac3937b7fce516b059c3e6d165d6092`).
   - `injected-result.txt` contained all 3 exact random markers: `T10_SKMAIN_0F828ED78378`, `T10_SKREF_B748B03F3789`, `T10_MCPMK_08B22DCA87D8`.
   - `mcp-invocation-trace.jsonl` existed **only** under `tasks/task-injected/artifacts/step-001-pi/` with `initialize` → `tools/list` → `tools/call (get_secret_marker)`.
   - `control-result.txt` = `T10_CONTROL_CLEAN`; zero `SKILL.md`, zero `mcp.json`, and zero MCP traces under `task-control`.
   - SHA-256 diff of `~/.csm/instances/pi-default` empty; `$T10/repo` `HEAD` unchanged.
4. **Pause → Global Update & Remove → Resume → New Run Rejection**:
   - While paused, updated `skill/blind-verify-skill` to v2 (`T10_SKMAIN_V2_AFTER_PAUSE`) and removed globally (`csm resources remove ... --apply`).
   - Paused run's pinned v1 snapshot retained `T10_SKMAIN_0F828ED78378`.
   - New `--dry-run` failed immediately with `resource_not_found`.
   - `csm resume --run-id t10-blind-plan --interrupt-id 8ec46f3e589206fb42d587b0f726018d --decision approve` completed cleanly (`status: completed`).
5. **Single-Builder `--resource-ref` on Default `codex-default` (`codex` `0.3.1`, `t10-blind-codex`)**:
   - Completed in **1 single turn** (`37.7s`, exit `0`, zero retries, branch `csm/t10-blind-codex`, commit `a3ed848f1b8d826d1d2ac84a677013b138b6bee4`).
   - `codex-blind.txt` contained all 3 exact random markers (`T10_CXMAIN_3287F26AE8E7`, `T10_CXREF_F19B4FB4F254`, `T10_MCPMK_08B22DCA87D8`), and `artifacts/step-001-codex/mcp-invocation-trace.jsonl` recorded `initialize` → `notifications/initialized` → `tools/list` → `tools/call (get_secret_marker)`.
   - Usage & cost (`csm status --rates`): `input=92,896` (`uncached=24,288`, `cached=68,608`), `output=938`, `reasoning=49`, `total=93,834` → `0.048316 USD` (matched rule `codex-openai-exact`).
6. **Live Persisted Extended `UsageDetail` & Exact Cost Closure (`t10-usage-detail-live`, `pi-default`)**:
   - Caught and fixed a real `DescribeCapabilitiesParams` validation omission in `internal/executor/pluginhost/execute.go` during T10 (plus added `TestExecutePopulatesUsageDetailForModernPlugin`).
   - Re-verified live on `pi-default` (`3.2s`): `csm status --run-id t10-usage-detail-live --rates "$T10/rates.json"` reported persisted `provider: deepseek`, `model: deepseek-flash`, `input: 6,264` (`uncached: 1,784`, `cached: 4,480`), `cache_write: 0` (`known_count: 1, unknown_count: 0`), `output: 391`, `provider_requests: 3` (`model_turns`, `known_count: 1, unknown_count: 0`), matched exact rule `pi-deepseek-flash-exact`, and produced exact decimal `estimated_total: "0.00078918"` USD.

---

## 5. A8 Rollback Drill & Residual Known Limitations

- **Upgrade/Rollback Drill (`$A8/drill`)**: Verified unverified upgrades invalidate `.verifications/` and `.audits/` fail-closed (`basic_usable: false`, `audit_status: pending_audit`), and verified rollback restores `basic_usable: true`, `contract_ok: true`, `audit_status: audited`.
- **Residual Honest Limitations**:
  - `codex` `0.3.1` (`CLI 0.171.0`): `model_discovery` (`codex debug models` supported offline) and `managed_rules` (`CODEX_HOME/rules`) remain honestly `UNIMPLEMENTED` (`basic_usable: true`, `completeness_audit.status: basic_usable_incomplete`); `managed_mcp` `http` subtype is `RESTRICTED` under default macOS host Seatbelt (`network_access: false`).
  - `pi` `0.3.1` (`CLI 1.1.0`): `completeness_audit.status: complete` (`ok: true`, `unknown: []`, `unimplemented: []`); `managed_mcp` `stdio` is `VERIFIED` natively (`--extension builtin:mcp`), while `http` subtype is `RESTRICTED` under default host Seatbelt (`network_access: false`); `paused_limit` is `UNSUPPORTED` (`print-mode.js:115-117` collapses provider errors to `stopReason="error"` + exit `1`).
  - `hermes` `0.3.0` (`CLI 1.0.2`): `completeness_audit.status: complete` (`ok: true`, `unknown: []`, `unimplemented: []`); `usage_accounting` is live `VERIFIED` across all 5 subtypes; `managed_mcp` remains `RESTRICTED` and `sandbox_owner` remains `configuration`; `model_discovery` (`hermes model` interactive TUI only) and `paused_limit` (`turn_exit.py:7-42` / `oneshot.py:28`) are `UNSUPPORTED`.
  - Default `~/.csm/resources` remains untouched/absent until the user adds their first global resource.

---

## 6. A9.2 Final Hardening, Capability Closure & Independent Subagent Blind Test

### 6.1 Dispatch-Layer Budget Enforcement (`internal/dispatchbudget`)
- Sunk hard turn quotas directly into CSM's dispatch layer:
  - New `internal/dispatchbudget` (`budget.go`, `budget_test.go`): thread-safe, `flock`-locked persistent JSON ledger (`0600` atomic writes), global shared cap (`--max-live-turns` / `CSM_MAX_LIVE_TURNS`), per-executor caps (`--executor-max-turns name=N,...` / `CSM_EXECUTOR_MAX_TURNS`), shared cross-process/cross-executor ledger (`--budget-ledger` / `CSM_BUDGET_LEDGER`), strictest-cap-wins ceiling protection (subsequent callers cannot raise an existing ledger's cap), conservative counting of unfinalized `"dispatched"` entries, and fail-closed on corrupt ledger files.
  - Wired directly inside `internal/executor/pluginhost/execute.go` **before `cmd.Start()`** (returns non-retryable `executor.FailureRequestBudget` / `OutcomeBlocked`, immediately halting single-builder retries, verification repair, review rework, Plan v2 parallel/rework waves, `executors verify --mode live`, and `executors check --live-auth` with `0` extra subprocess launches).
  - Run-scoped default ledger (`<state-dir>/<run-id>/dispatch-budget.json`) auto-persists across `csm run` and `csm resume`; `skills/csm-expand/scripts/onboard.py` forwards remaining turns and a dispatch ledger directly to `csm executors verify --mode live`.
  - Verified under `-race` in `internal/dispatchbudget` (6 tests), `internal/executor/pluginhost/dispatch_budget_test.go` (cross-plugin `alpha-exec`/`beta-exec` spawn counter proving `beta-exec` never starts), and `internal/cli/dispatch_budget_test.go` (protocol retry, verify rework, review rework, and cross-executor shared quota).

### 6.2 Cost Engine Fixes (`internal/usage/cost.go`, `usage.go`, `internal/cli/usage_report.go`)
- **Deterministic Specificity-Ranked Rate Matching**: Replaced slice-order matching with bitmask specificity (`model:+8`, `provider:+4`, `executor:+2`, `billing_mode:+1`), checking all non-empty filters (including `provider` on executor fallback rules and `executor` on model rules) and failing closed with `ambiguous_rate_rule` on equal-specificity + identical-`effective_from` ties.
- **Effective Time (`effective_from`)**: Added `ObservedAt` on `RawRecord`/`NormalizedAttempt` and durable `RecordedAt` on `workflow.StepTokenUsage`; `validateRateCard` validates `YYYY-MM-DD` / RFC3339; future rules (`effective_from > observed_at`) are excluded (`no_effective_rate` if no earlier rule exists), and latest `effective_from <= observed_at` wins within top specificity.
- **Billing Mode (`billing_mode`)**: Explicit non-metered exclusions (`subscription_plan`, `local_model`, `free_tier`, `included_plan`, `flat_rate_plan`, `unknown_billing_mode`) and strict `billing_mode_mismatch` rejection when specialized rules (e.g., `batch`) do not match.
- **Unknown Usage & Dotenv Credential Fix**:
  - Refuses to guess `cached_input` when unknown on rules with `cached_input != uncached_input` (`unknown_cached_input_usage`); flags unknown `cache_write` / `reasoning_output` in `partial_components` with `estimated_total = null`; populates explicit `incomplete_reason` across all incomplete scopes (`unpriced_attempts`, `unknown_priced_components`, `multi_currency_scope`); demotes empty `"known": true` receipts to `unknown_usage`; treats zero `cache_write_tokens` (`0`) unambiguously without requiring `input_includes_cache_write`.
  - Fixed a live dotenv false positive caught on `hermes-default` (`~/.hermes/.env`): `usageDetailRedactor` in `internal/executor/pluginhost/usage_ext.go` checks credential keys/high-entropy values & session paths while allowing non-secret dotenv config strings (`provider=deepseek`, `model=deepseek-flash`), preserving full `UsageDetail` persistence on Hermes.
  - Strict `jsonv2.RejectUnknownMembers(true)` parsing on `--rates` JSON files (`TestLoadAndEstimateCostRejectsUnknownTopLevelFields`).

### 6.3 Completed Capability Audits (Zero Lazy `UNKNOWN` Remaining)
- **Live Hermes `UsageDetail` Verification (`a9-hermes-usage-live-2`, 1/1 turn)**:
  - Executed `hermes-default` under `--max-live-turns 1` and reconciled with a 3-version `effective_from` rate card (`2026-01-01`, `2026-12-01`, `2027-01-01`).
  - Persisted `provider=deepseek`, `model=deepseek-flash`, `input=36,126` (`uncached=9,758`, `cached=26,368`), `cache_write=0`, `output=570`, `reasoning=45`, `total=36,696`, `provider_requests=3`, matched `deepseek-flash-current` (`effective_from: 2026-12-01`), exact decimal `estimated_total: "0.003709944"` USD (`completeness: complete_executor_only`).
  - Promoted `hermes` `usage_accounting` (all 5 subtypes) to `VERIFIED`.
- **Final Bound Audit Matrix (`csm executors audit codex|pi|hermes`)**:
  - `codex` (`0.3.1`, CLI `0.171.0`): `status: basic_usable_incomplete` (`basic_usable: true`, `verified: 13`, `unsupported: 2`, `unimplemented: ["model_discovery", "managed_rules"]`, `unknown: []`; `managed_mcp` `stdio=VERIFIED`, `http=RESTRICTED` with `RestrictionEvidence`).
  - `pi` (`0.3.1`, CLI `1.1.0`): `status: complete` (`ok: true`, `basic_usable: true`, `verified: 12`, `unsupported: 5`, `unimplemented: []`, `unknown: []`; `managed_mcp` `stdio=VERIFIED`, `http=RESTRICTED`; `paused_limit=UNSUPPORTED` citing `print-mode.js:115-117`).
  - `hermes` (`0.3.0`, CLI `1.0.2`): `status: complete` (`ok: true`, `basic_usable: true`, `verified: 9`, `unsupported: 7`, `restricted: ["managed_mcp"]`, `unimplemented: []`, `unknown: []`; `model_discovery=UNSUPPORTED` citing `hermes model --help`; `paused_limit=UNSUPPORTED` citing `turn_exit.py:7-42` / `oneshot.py:28`).

### 6.4 Truly Independent Subagent Blind Test & Defects Resolved
- Executed via an isolated `self` subagent (`conversationId: 522c4726-9edb-424f-872f-11257353caa6`) with **zero source-code reads**, relying strictly on `PATH` `csm`, `README.md`, `skills/csm/SKILL.md`, and a fresh directory (`$A9/independent-blind-host`) under a 3-turn shared dispatch budget (`shared-ledger.json`):
  - **Stage 1 (Discovery & Publication)**: `csm version`, `csm plugins verify codex|pi|hermes`, `csm executors check/audit codex|pi|hermes`, `csm instances list` all passed; empty `--resources-dir` created no directory on disk.
  - **Stage 2–4 (Plan v2 Shared-Instance Isolation, Update/Remove, Pinned Resume)**: `blind-plan-v2` (3/3 live turns on `pi-default`) verified `task-injected` (`BLIND_BODY_31FAC0DCD628`, `BLIND_COMP_53C51EF5911F`, `BLIND_MCP_A30784562627`), clean `task-control` isolation (`CONTROL_CLEAN`), v2 update (`BLIND_V2_NEW_768FCC4E375A`) + MCP removal while paused, pinned v1 preservation on `--decision revise` resume, clean approval completion, and fail-closed `resource_not_found` on new run.
  - **Stage 5 (Cross-Executor Shared Budget Block)**: `hermes-default` with `--budget-ledger shared-ledger.json --max-live-turns 10` failed closed in `427ms` (`error.code: request_budget_exhausted`, `exit_code: -1`) before spawning `hermes`; ledger stayed strictly `3/3` (`pi: 3`, `hermes: 0`).
  - **Stage 6 (Multi-Version Rate Card Reconciliation)**: All 3 attempts matched `2026-12-01` (rejecting `2026-01-01`, future `2027-01-01`, and `billing_mode: "batch"` decoy); exact manual decimal sum `0.014726124 USD` matched `cost_report.by_currency.USD.estimated_total` identically.
- **5 Real Defects Caught by the Blind Subagent & Fixed Immediately**:
  1. **HIGH — `pi 0.3.0` `--no-extensions` disabled Pi 1.1.0's `builtin:mcp` extension**: Fixed in **`pi 0.3.1`** (`~/.csm/plugin-src/pi/main.go`) by passing `--extension builtin:mcp` when `MCPEnabled == true` (retaining `--no-extensions --no-mcp` otherwise), live-verified G1–G8 (`2/2` turns), promoted to `~/.csm/plugins/pi`, and verified in 1 live turn (`pi-native-mcp-check`, 6s) where Pi natively invoked `mcp__native_mcp__get_native_mcp_marker` as its first `toolCall` (with `mcp-native-trace.jsonl` recording `tools/call` and `native_marker.txt` = `PI_NATIVE_MCP_TOOL_9F8E7D6C`).
  2. **MEDIUM — `csm resume --decision revise --resources-dir <dir>` falsely rejected as replan**: Fixed in `internal/cli/plan_resume.go`.
  3. **MEDIUM — `--rates` silently ignored unknown top-level JSON keys**: Fixed with strict `jsonv2.RejectUnknownMembers(true)` + non-empty rule validation in `internal/cli/usage_report.go`.
  4. **LOW — Plan v2 `--dry-run` reported schema `14` instead of `15`**: Fixed in `internal/cli/plan.go`.
  5. **LOW — Blind-operator schema docs**: Added exact `mcp.json`, `rates.json`, and dispatch-budget flag reference to `skills/csm/SKILL.md` and `README.md`, and synced all installed skills byte-for-byte to `~/.gemini/config/plugins/csm/skills/`.


## 7. A10 release verification

2026-12-14 · Local release · CEPP v2 · Plan v2 storage 15

### 7.1 Runtime and release controls

- Installed the CLI on the normal PATH. Rebuilt Monitor and compared the distributed files in the Codex plugin cache, the local marketplace directory actually referenced by its MCP server, and the Gemini plugin directory. Checked all three Skills, including both Python drivers. Existing host processes may need to reload their cached instructions or restart Monitor.
- Strict dispatch ledger decoding rejects missing or duplicate fields, wrong formats, invalid IDs and limits, inconsistent consumption, and malformed completion records before reservation. A missing file initializes a new ledger. An existing corrupt file remains unchanged. A pending dispatch still consumes one turn. The onboarding driver preserves an explicit shared CSM ledger and accounts for the separate native ambient authentication challenge.
- Live acceptance reports retain numeric turn counters and request scope. Raw conversations, authentication selectors and session directories are excluded from these new fields. Optional counters distinguish explicit zero from absent values. Model turns can include underlying provider retries and do not measure network requests.
- Replayed the original synthetic rate cases. Incompatible provider and ambiguous rules now yield no estimate. A future or less specific rule no longer supersedes the matching rate. Exact estimates exclude external-host spend.
- The user-level adapters remain separate from Core. Each release package was staged in a private plugin store, checked offline, exercised with the real CLI, then published with verified bindings. Local package and source backups precede each upgrade.

### 7.2 Acceptance and limits

| Candidate | Dispatches | Result |
|---|---:|---|
| Codex 0.3.2 | 2 | G1–G8 passed, including the managed rule marker and continuation. The isolated bundled catalog exposes visible model IDs and effort levels. Account entitlement is not inferred. |
| Pi 0.3.2 | 2 | G1–G8 passed. Cache writes of zero were present on both receipts. The subsequent blind test found an additional native reasoning field. |
| Hermes 0.3.1 | 1 | G2 found a changing private home during the integrity scan. G6 stopped before continuation. Candidate withheld. |
| Hermes 0.3.2 | 2 | G1–G8 passed after a bounded wait for stable home metadata before the unchanged integrity scan. Configuration isolation only. Managed MCP remains restricted. |
| Pi 0.3.2 independent Plan v2 | 3 | Shared-instance control and injected tasks, targeted revision, approval and rejection of removed references passed. |

The first ledger consumed 5 of 6 turns. After approval for one additional Hermes turn, a separate ledger covered its two remaining turns. The blind host used a separate 3-turn cap. These ten dispatches include the unsuccessful first Hermes attempt. No unused authorization transfers to another executor.

Codex loads text guidance from a private `CODEX_HOME/AGENTS.md` in deterministic path order. Session staging removes stale overrides, rejects executable policy files and cleans guidance after use. The CLI retains `--ignore-rules` for command permissions. Discoverable model names come from `codex debug models --bundled` in a disposable home. The model override remains open to explicitly selected account-only models. Codex and Pi managed MCP coverage is limited to stdio.

### 7.3 Independent host and accounting

A fresh host used the public CLI and documentation. Run `blind-pi` stored schema 15 and pinned Pi 0.3.2 on both nodes. After the first review pause the global Skill was updated, then both the Skill and the MCP declaration were removed. The targeted revision loaded the original Skill and companion and invoked `mcp__beacon__fresh_marker` again. The control task received neither resource. Fresh dry runs referencing the removed resources failed. The approved and verified commit was `0bddf4cae8802411486aed74f7e92207ef38ced6`. A complete Plan v2 example was added to the installed Skill after the host encountered ambiguous wiring.

The three dispatches produced 4,307, 13,355 and 14,223 tokens. Native assistant events reported 30,116 input tokens, including 23,552 cached, and 1,769 output tokens. Of the output, 226 were reasoning tokens. Pi 0.3.2 missed this field. Replaying the twelve redacted counter samples against 0.3.3 recovered 139, 8 and 79 reasoning tokens with the same 31,885 total. Original Run records were left unchanged.

### 7.4 Local reproducibility and limits

The root module and standalone SDK passed `go vet ./...` and `go test -count=1 ./...`. Ten Core packages and the adapter suites passed race checks. Monitor passed six tests and Python passed five. The focused CLI suite was repeated after the Skill and delivery wording changes.

The private adapter source archive is a separate local Git repository. Commit `b58051619a18dacf619e11e065529e40769c1918` contains the three 0.3.2 sources. Commit `13658139827587f485c4b2776d59beded01383a8` adds Pi 0.3.3. Rebuilds use the same local SDK with `GOWORK=off go build -buildvcs=false -trimpath`. Local package binaries, audit evidence, dispatch ledgers and the independent report are retained outside the Core repository. Historical workflow data was not rewritten.

| Adapter package | SHA-256 of executable |
|---|---|
| codex 0.3.2 | `6fbaf603d35c6f1c1e510f981a6fc5ae3a3bad5be72a5c40df749670d1c35e0b` |
| hermes 0.3.2 | `24f24a3949d42860f40dc9625901017a19db3c0f14f1d3154ac4493813928b36` |
| pi 0.3.2 | `5e849651a2a71966b13b30becac764506a90cf9bb726f2e37b742fbf064304eb` |
| pi 0.3.3 | `0d03d8e9e89ce4867f118d86c1c4f741639fc18d3fa156c3aab44183a9001ad2` |

### 7.5 Published state after ten dispatches

The installed Codex and Hermes 0.3.2 packages passed the completeness audit within the limitations above. Pi 0.3.2 remains usable. Its corrected audit records `usage_accounting` as incomplete because it omits native reasoning tokens. Pi 0.3.3 passed offline tests and the recorded counter replay. Its binary requires a fresh two-turn live acceptance before promotion. The independent host results in §7.3 apply to 0.3.2.

The CLI now exposes both Plan schemas in `csm version`. Existing clients retain `task_plan_storage_schema_version` (14). Hosts selecting Plan v2 can check `task_plan_v2_storage_schema_version` (15) against dry-run output.
