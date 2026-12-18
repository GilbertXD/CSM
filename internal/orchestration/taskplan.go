package orchestration

import (
	"context"
	"github.com/cloudwego/eino/callbacks"

	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/cloudwego/eino/compose"
)

// PlanWaves preserves the static preview and older storage bindings only.
// Execution uses the dependency edges, never the preview groups.
func PlanWaves(p workflow.TaskPlan, g *workflow.TaskGraph, executors map[string]string) [][]string {
	var waves [][]string
	for _, group := range g.Groups {
		var system, builders []string
		for _, id := range group {
			if g.Tasks[id].Dispatch() {
				builders = append(builders, id)
			} else {
				system = append(system, id)
			}
		}
		for len(builders) > 0 {
			counts := map[string]int{}
			var wave, rest []string
			for _, id := range builders {
				name := executors[id]
				if limit := p.ExecutorLimits[name]; len(wave) >= p.MaxParallel || limit > 0 && counts[name] >= limit {
					rest = append(rest, id)
					continue
				}
				counts[name]++
				wave = append(wave, id)
			}
			waves = append(waves, wave)
			builders = rest
		}
		for _, id := range system {
			waves = append(waves, []string{id})
		}
	}
	return waves
}

// Publication is the edge value. An absent version blocks a dependent even
// if its lambda was triggered during a superseded traversal.
type Publication struct {
	Version       int
	Commit, State string
}
type Inputs = map[string]Publication

func RunTaskGraph(ctx context.Context, p workflow.TaskPlan, g *workflow.TaskGraph, run func(context.Context, string, Inputs) Publication, observe func(string)) error {
	graph := compose.NewGraph[Inputs, Inputs]()
	for _, task := range p.Tasks {
		id := task.ID
		if err := graph.AddLambdaNode("task-"+id, compose.InvokableLambda(func(ctx context.Context, in Inputs) (Inputs, error) {
			for _, dep := range task.Depends {
				v := in[dep]
				if v.State != "completed" && !(v.State == "pending_revalidation" && (task.Kind == "join" || task.Role == "verifier")) {
					return Inputs{id: {State: "blocked"}}, nil
				}
			}
			return Inputs{id: run(ctx, id, in)}, nil
		}), compose.WithNodeName(id)); err != nil {
			return err
		}
	}
	for _, task := range p.Tasks {
		if len(task.Depends) == 0 {
			if err := graph.AddEdge(compose.START, "task-"+task.ID); err != nil {
				return err
			}
		}
		for _, dep := range task.Depends {
			if err := graph.AddEdge("task-"+dep, "task-"+task.ID); err != nil {
				return err
			}
		}
	}
	for _, end := range g.Ends {
		if err := graph.AddEdge("task-"+end, compose.END); err != nil {
			return err
		}
	}
	runner, err := graph.Compile(ctx, compose.WithNodeTriggerMode(compose.AllPredecessor))
	if err != nil {
		return err
	}
	handler := callbacks.NewHandlerBuilder().OnEndFn(func(ctx context.Context, info *callbacks.RunInfo, out callbacks.CallbackOutput) context.Context {
		if _, ok := g.Tasks[info.Name]; ok {
			observe(info.Name)
		}
		return ctx
	}).Build()
	_, err = runner.Invoke(ctx, Inputs{}, compose.WithCallbacks(handler))
	return err
}
