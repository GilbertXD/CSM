package workflow

import (
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/GilbertXD/CSM/internal/permission"
)

// TaskPlan is deliberately separate from the fixed graph's Planner output.
// Version is the wire format. Revisions of a running plan have a separate counter.
type TaskPlan struct {
	Version        int            `json:"version"`
	MaxParallel    int            `json:"max_parallel"`
	ExecutorLimits map[string]int `json:"executor_limits,omitempty"`
	Budgets        struct {
		Run struct {
			MaxAttempts int `json:"max_attempts"`
			MaxReplans  int `json:"max_replans"`
		} `json:"run"`
		PerTask TaskBudget `json:"per_task"`
	} `json:"budgets"`
	Repair struct {
		ResumeRounds  int    `json:"verify_resume_rounds"`
		ReviewSession string `json:"review_session"`
	} `json:"repair_policy"`
	Verification struct {
		GlobalPaths []string    `json:"global_paths,omitempty"`
		Checks      []PlanCheck `json:"checks"`
	} `json:"verification"`
	Tasks []PlanTask `json:"tasks"`
}

type TaskBudget struct {
	Verify   int `json:"verify_repairs"`
	Review   int `json:"review_repairs"`
	Env      int `json:"env_retries"`
	Protocol int `json:"protocol_retries"`
}

// ResourceRef binds a managed resource from the user-level resource store
// to a Plan v2 Builder task (or single-Builder run).
type ResourceRef struct {
	ID      string `json:"id"`
	Version int    `json:"version,omitempty"`
	SHA256  string `json:"sha256,omitempty"`
}

type InputRef struct {
	Graph   int    `json:"graph_id"`
	Node    string `json:"node_id"`
	Version int    `json:"version"`
	Kind    string `json:"kind"`
	Session string `json:"session,omitempty"`
}
type PlanTask struct {
	Imports []InputRef `json:"imports,omitempty"`

	SelfCheck               string             `json:"self_check,omitempty"`
	Completion              string             `json:"completion,omitempty"`
	Interfaces              string             `json:"interfaces,omitempty"`
	Permissions             permission.Profile `json:"permissions,omitempty"`
	ID                      string             `json:"id"`
	Role                    string             `json:"role,omitempty"`
	Kind                    string             `json:"kind,omitempty"`
	Depends                 []string           `json:"depends_on,omitempty"`
	Task                    string             `json:"task,omitempty"`
	Executor                string             `json:"executor,omitempty"`
	Instance                string             `json:"instance,omitempty"`
	Checks                  []string           `json:"checks,omitempty"`
	Inputs                  []string           `json:"inputs,omitempty"`
	Outputs                 []string           `json:"outputs,omitempty"`
	RevalidateWith          []string           `json:"revalidate_with,omitzero"`
	Workspace               string             `json:"workspace,omitempty"`
	Model                   string             `json:"model,omitempty"`
	Effort                  string             `json:"effort,omitempty"`
	Instructions            string             `json:"instructions,omitempty"`
	Skills                  []string           `json:"skills,omitempty"`
	SkillsDir               string             `json:"skills_dir,omitempty"`
	RulesDir                string             `json:"rules_dir,omitempty"`
	MCPFile                 string             `json:"mcp_file,omitempty"`
	ResourceRefs            []ResourceRef      `json:"resource_refs,omitempty"`
	RequireResume           bool               `json:"require_resume,omitempty"`
	RequireNativeSandbox    bool               `json:"require_native_sandbox,omitempty"`
	RequireNetworkIsolation bool               `json:"require_network_isolation,omitempty"`
}

type PlanCheck struct {
	ID        string   `json:"id"`
	Depends   []string `json:"depends_on,omitempty"`
	Paths     []string `json:"paths,omitempty"`
	Targets   []string `json:"targets,omitempty"`
	AlwaysRun bool     `json:"always_run,omitempty"`
}

func DefaultTaskPlan() TaskPlan {
	var p TaskPlan
	p.MaxParallel = 1
	p.Repair.ResumeRounds = 2
	p.Repair.ReviewSession = "new"
	p.Budgets.Run.MaxAttempts = 12
	p.Budgets.Run.MaxReplans = 1
	p.Budgets.PerTask = TaskBudget{Verify: 3, Review: 1, Env: 1, Protocol: 1}
	return p
}

func unique(values []string) error {
	seen := map[string]bool{}
	for _, v := range values {
		if seen[v] || v == "" {
			return fmt.Errorf("duplicate or empty reference %q", v)
		}
		seen[v] = true
	}
	return nil
}

// Declaration order breaks ties between independent nodes.
func order[T any](nodes []T, fields func(T) (string, []string)) ([][]string, error) {
	deps := map[string][]string{}
	seen := map[string]bool{}
	for _, n := range nodes {
		id, d := fields(n)
		key := strings.ToLower(id)
		if ValidateRunID(id) != nil || seen[key] {
			return nil, fmt.Errorf("duplicate or invalid ID %q", id)
		}
		if err := unique(d); err != nil {
			return nil, fmt.Errorf("%s: %w", id, err)
		}
		seen[key] = true
		deps[id] = d
	}
	for id, d := range deps {
		for _, ref := range d {
			if _, ok := deps[ref]; !ok {
				return nil, fmt.Errorf("%s: unknown dependency %q", id, ref)
			}
		}
	}
	var groups [][]string
	for len(deps) > 0 {
		var group []string
		var blocked string
		for _, n := range nodes {
			id, _ := fields(n)
			d, ok := deps[id]
			if !ok {
				continue
			}
			if slices.ContainsFunc(d, func(ref string) bool { _, ok := deps[ref]; return ok }) {
				blocked = id
				continue
			}
			group = append(group, id)
		}
		if len(group) == 0 {
			return nil, fmt.Errorf("dependency cycle blocking %q", blocked)
		}
		for _, id := range group {
			delete(deps, id)
		}
		groups = append(groups, group)
	}
	return groups, nil
}

func checkPaths(paths []string) error {
	if err := unique(paths); err != nil {
		return err
	}
	for _, p := range paths {
		clean := strings.TrimSuffix(p, "/")
		if clean == "." || !fs.ValidPath(clean) || strings.ContainsAny(p, "\\\x00\n\r") || slices.Contains(strings.Split(strings.ToLower(clean), "/"), ".git") {
			return fmt.Errorf("invalid artifact path %q", p)
		}
	}
	return nil
}

func (t PlanTask) Plain() bool    { return t.Kind == "" && t.Role == "" }
func (t PlanTask) Dispatch() bool { return t.Plain() || t.Role == "builder" }

type TaskGraph struct {
	Ends []string

	Groups     [][]string
	Tasks      map[string]PlanTask
	Checks     map[string]PlanCheck
	CheckOrder []string
	// Source identifies the checkout verified or reviewed by a read-only node.
	Source              map[string]string
	Ancestors           map[string]map[string]bool
	RevalidateSource    map[string]string
	RevalidateVerifiers map[string][]string
	Final               string
}

func (p TaskPlan) Compile(commands []VerifyCommandSpec) (*TaskGraph, error) {
	b := p.Budgets
	if (p.Version < 1 || p.Version > 3) || p.MaxParallel < 1 || b.Run.MaxAttempts < 1 || min(b.Run.MaxReplans, b.PerTask.Verify, b.PerTask.Review, b.PerTask.Env, b.PerTask.Protocol, p.Repair.ResumeRounds) < 0 || p.Repair.ReviewSession != "new" {
		return nil, errors.New("invalid plan version, parallelism, budget or repair policy")
	}
	for k, n := range p.ExecutorLimits {
		if n < 1 || ValidateRunID(k) != nil {
			return nil, fmt.Errorf("invalid executor limit for %q", k)
		}
	}
	groups, err := order(p.Tasks, func(t PlanTask) (string, []string) { return t.ID, t.Depends })
	if err != nil {
		return nil, fmt.Errorf("tasks: %w", err)
	}
	checks, err := order(p.Verification.Checks, func(c PlanCheck) (string, []string) { return c.ID, c.Depends })
	if err != nil {
		return nil, fmt.Errorf("checks: %w", err)
	}
	if err = checkPaths(p.Verification.GlobalPaths); err != nil {
		return nil, err
	}
	g := &TaskGraph{
		Groups: groups, Tasks: map[string]PlanTask{}, Checks: map[string]PlanCheck{},
		CheckOrder: slices.Concat(checks...), Source: map[string]string{}, Ancestors: map[string]map[string]bool{},
		RevalidateSource: map[string]string{}, RevalidateVerifiers: map[string][]string{},
	}
	for _, t := range p.Tasks {
		if !(p.Version == 3 && t.Plain()) && t.Kind == "" && t.Role != "builder" && t.Role != "verifier" && t.Role != "reviewer" {
			return nil, fmt.Errorf("task %s: unknown role %q", t.ID, t.Role)
		}
		g.Tasks[t.ID] = t
	}
	for _, c := range p.Verification.Checks {
		if err := checkPaths(c.Paths); err != nil {
			return nil, fmt.Errorf("check %s: %w", c.ID, err)
		}
		if err := unique(c.Targets); err != nil {
			return nil, fmt.Errorf("check %s: %w", c.ID, err)
		}
		for _, id := range c.Targets {
			if g.Tasks[id].Role != "builder" {
				return nil, fmt.Errorf("check %s: unknown builder target %q", c.ID, id)
			}
		}
		g.Checks[c.ID] = c
	}
	used := map[string]bool{}
	for _, id := range slices.Concat(groups...) {
		t := g.Tasks[id]
		if len(t.Imports) > 0 {
			if p.Version != 3 || !t.Dispatch() {
				return nil, errors.New("imports require a Plan 3 executor node")
			}
			code, session := 0, 0
			for _, ref := range t.Imports {
				if ref.Graph < 1 || ref.Version < 1 || ValidateRunID(ref.Node) != nil {
					return nil, errors.New("invalid input reference")
				}
				switch ref.Kind {
				case "git":
					code++
				case "result":
				default:
					return nil, errors.New("expected git or result input")
				}
				switch ref.Session {
				case "":
				case "prefer", "require":
					session++
				default:
					return nil, errors.New("invalid session preference")
				}
			}
			if session > 1 || code > 1 || code == 1 && (t.Role != "builder" || len(t.Depends) > 0) {
				return nil, errors.New("one git input per root Builder and at most one session")
			}
		}
		if p.Version == 1 && len(t.ResourceRefs) > 0 {
			return nil, fmt.Errorf("task %s: resource_refs requires plan version 2", id)
		}
		if p.Version == 1 && t.RevalidateWith != nil {
			return nil, fmt.Errorf("task %s: revalidate_with requires plan version 2", id)
		}
		if err := g.validateTask(t, used); err != nil {
			return nil, fmt.Errorf("task %s: %w", id, err)
		}
		if t.Role == "reviewer" && len(g.Ancestors[id]) == len(p.Tasks)-1 {
			g.Final = id
		}
	}
	ends := map[string]bool{}
	for _, t := range p.Tasks {
		for _, d := range t.Depends {
			ends[d] = true
		}
	}
	for _, t := range p.Tasks {
		if !ends[t.ID] {
			g.Ends = append(g.Ends, t.ID)
		}
	}
	if len(g.Ends) == 0 {
		return nil, errors.New("empty graph")
	}
	if p.Version == 3 && g.Final == "" {
		if len(commands)+len(g.Checks)+len(p.Verification.GlobalPaths) > 0 {
			return nil, errors.New("trusted checks require an engineering graph")
		}
		for _, t := range p.Tasks {
			if t.Role == "reviewer" || t.Role == "verifier" || len(t.RevalidateWith) > 0 {
				return nil, errors.New("incomplete engineering graph")
			}
		}
		return g, nil
	}
	if g.Final == "" {
		return nil, errors.New("a final external reviewer must depend on all tasks")
	}
	if len(g.Checks) == 0 || len(used) != len(g.Checks) {
		return nil, errors.New("all declared checks must be assigned to verifiers")
	}
	locked := map[string]bool{}
	for _, c := range commands {
		if !used[c.ID] || locked[c.ID] {
			return nil, fmt.Errorf("unassigned or duplicate trusted command %q", c.ID)
		}
		locked[c.ID] = true
	}
	for _, id := range g.CheckOrder {
		if !locked[id] {
			return nil, fmt.Errorf("missing trusted --verify-spec command %q", id)
		}
	}
	if err := g.validateRevalidation(slices.Concat(groups...)); err != nil {
		return nil, err
	}
	return g, nil
}

func (g *TaskGraph) validateTask(t PlanTask, used map[string]bool) error {
	a := map[string]bool{}
	g.Ancestors[t.ID] = a
	sources := []string{}
	verified := false
	for _, id := range t.Depends {
		a[id] = true
		for k := range g.Ancestors[id] {
			a[k] = true
		}
		src := g.Source[id]
		if !g.Tasks[id].Plain() && !slices.Contains(sources, src) {
			sources = append(sources, src)
		}
		if g.Tasks[id].Role == "verifier" || g.Tasks[id].Role == "reviewer" {
			verified = true
		}
	}
	if !t.Plain() && slices.ContainsFunc(t.Depends, func(d string) bool { return g.Tasks[d].Plain() }) {
		return errors.New("code dependency requires a Git result")
	}
	g.Source[t.ID] = t.ID
	if err := t.Permissions.Validate(); err != nil {
		return err
	}
	if !t.Dispatch() && (t.SelfCheck != "" || t.Completion != "" || t.Interfaces != "" || t.Permissions != nil || t.Instance != "" || t.Model != "" || t.Effort != "" || t.Workspace != "" || len(t.Inputs)+len(t.Outputs)+len(t.Skills)+len(t.ResourceRefs) > 0 || t.RevalidateWith != nil || t.SkillsDir != "" || t.RulesDir != "" || t.MCPFile != "" || t.Instructions != "" || t.RequireResume || t.RequireNativeSandbox || t.RequireNetworkIsolation) {
		return errors.New("only builders accept execution settings")
	}
	if t.Role != "reviewer" && !t.Dispatch() && t.Executor != "" || t.Role != "verifier" && len(t.Checks) != 0 {
		return errors.New("conflicting node settings")
	}
	if t.Kind != "" {
		if t.Kind != "join" || t.Role != "" || len(sources) < 2 || t.Task != "" {
			return errors.New("join requires distinct sources and no role")
		}
		return nil
	}
	switch t.Role {
	case "", "builder":
		if t.Plain() {
			if t.Workspace != "" && t.Workspace != "direct" || len(t.Inputs)+len(t.Outputs) > 0 || t.RevalidateWith != nil || t.Interfaces != "" || t.SelfCheck != "" || t.Completion != "" {
				return errors.New("plain task accepts only an isolated or direct workspace and result inputs")
			}
		}

		if (t.Executor == "") == (t.Instance == "") || strings.TrimSpace(t.Task) == "" || !t.Plain() && (t.Workspace != "worktree" || len(sources) > 1) {
			return errors.New("builder needs a task, one executor or instance, worktree and at most one source (use join)")
		}
		if err := checkPaths(t.Inputs); err != nil {
			return err
		}
		if err := checkPaths(t.Outputs); err != nil {
			return err
		}
		if t.RevalidateWith != nil {
			if len(t.RevalidateWith) == 0 {
				return errors.New("revalidate_with must not be empty")
			}
			if err := unique(t.RevalidateWith); err != nil {
				return fmt.Errorf("revalidate_with: %w", err)
			}
			if len(t.Inputs) == 0 || len(t.Outputs) == 0 {
				return errors.New("revalidate_with requires explicit inputs and outputs")
			}
			if len(sources) == 0 {
				return errors.New("revalidate_with requires an upstream dependency")
			}
			for _, cid := range t.RevalidateWith {
				if _, ok := g.Checks[cid]; !ok {
					return fmt.Errorf("revalidate_with: unknown check %q", cid)
				}
			}
		}
		if err := unique(t.Skills); err != nil {
			return err
		}
		for _, s := range t.Skills {
			if ValidateRunID(s) != nil {
				return fmt.Errorf("invalid skill %q", s)
			}
		}
		seenRefs := map[string]bool{}
		for _, ref := range t.ResourceRefs {
			kind, name, ok := strings.Cut(ref.ID, "/")
			if !ok || (kind != "skill" && kind != "mcp" && kind != "rules" && kind != "instructions") || ValidateRunID(name) != nil || ref.Version < 0 || seenRefs[ref.ID] {
				return fmt.Errorf("invalid or duplicate resource_ref %q", ref.ID)
			}
			seenRefs[ref.ID] = true
		}
	case "verifier":
		if len(sources) != 1 || len(t.Checks) == 0 {
			return errors.New("verifier requires one source and named checks")
		}
		g.Source[t.ID] = sources[0]
		if err := unique(t.Checks); err != nil {
			return err
		}
		for _, id := range t.Checks {
			c, ok := g.Checks[id]
			if !ok {
				return fmt.Errorf("unknown check %q", id)
			}
			for _, target := range c.Targets {
				if !a[target] {
					return fmt.Errorf("check %s target %s is not upstream", id, target)
				}
			}
			for _, dep := range c.Depends {
				if !slices.Contains(t.Checks, dep) {
					return fmt.Errorf("check %s needs %s in this verifier", id, dep)
				}
			}
			used[id] = true
		}
	case "reviewer":
		if t.Executor != "external" || len(sources) != 1 || !verified {
			return errors.New("external review requires verification of the same source")
		}
		g.Source[t.ID] = sources[0]
	}
	return nil
}

func (g *TaskGraph) validateRevalidation(ordered []string) error {
	for _, id := range ordered {
		t := g.Tasks[id]
		if t.Role != "builder" || len(t.RevalidateWith) == 0 {
			continue
		}
		pureJoinReach := map[string]bool{t.ID: true}
		for _, nid := range ordered {
			n := g.Tasks[nid]
			if n.Kind != "join" || !g.Ancestors[nid][t.ID] {
				continue
			}
			hasInterveningBuilder := false
			for anc := range g.Ancestors[nid] {
				if anc != t.ID && g.Tasks[anc].Role == "builder" && g.Ancestors[anc][t.ID] {
					hasInterveningBuilder = true
					break
				}
			}
			if !hasInterveningBuilder {
				pureJoinReach[nid] = true
			}
		}
		coveredBySource := map[string]map[string]bool{}
		coveredAnywhere := map[string]bool{}
		for _, vid := range ordered {
			v := g.Tasks[vid]
			if v.Role != "verifier" {
				continue
			}
			src := g.Source[vid]
			if !pureJoinReach[src] {
				continue
			}
			for _, cid := range t.RevalidateWith {
				if slices.Contains(v.Checks, cid) {
					if coveredBySource[src] == nil {
						coveredBySource[src] = map[string]bool{}
					}
					coveredBySource[src][cid] = true
					coveredAnywhere[cid] = true
				}
			}
		}
		for _, cid := range t.RevalidateWith {
			if !coveredAnywhere[cid] {
				return fmt.Errorf("task %s: revalidate_with check %q cannot verify candidate via zero or more joins", t.ID, cid)
			}
		}
		var targetSource string
		for _, nid := range ordered {
			if pureJoinReach[nid] && len(coveredBySource[nid]) == len(t.RevalidateWith) {
				targetSource = nid
				break
			}
		}
		if targetSource == "" {
			return fmt.Errorf("task %s: revalidate_with checks must verify the same candidate source", t.ID)
		}
		var targetVerifiers []string
		for _, vid := range ordered {
			v := g.Tasks[vid]
			if v.Role != "verifier" || g.Source[vid] != targetSource {
				continue
			}
			if slices.ContainsFunc(t.RevalidateWith, func(cid string) bool { return slices.Contains(v.Checks, cid) }) {
				targetVerifiers = append(targetVerifiers, vid)
			}
		}
		for _, did := range ordered {
			if !g.Ancestors[did][t.ID] {
				continue
			}
			d := g.Tasks[did]
			if d.Role != "builder" && d.Role != "reviewer" {
				continue
			}
			for _, vid := range targetVerifiers {
				if !g.Ancestors[did][vid] {
					if d.Role == "builder" {
						return fmt.Errorf("task %s: unverified candidate can be consumed by builder %s before revalidation by %s", t.ID, d.ID, vid)
					}
					return fmt.Errorf("task %s: candidate can reach reviewer %s without required revalidation by %s", t.ID, d.ID, vid)
				}
			}
		}
		g.RevalidateSource[t.ID] = targetSource
		g.RevalidateVerifiers[t.ID] = targetVerifiers
	}
	return nil
}
