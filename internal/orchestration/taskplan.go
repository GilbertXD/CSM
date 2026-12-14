package orchestration

import (
	"context"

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
			if g.Tasks[id].Role == "builder" {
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

// RunTaskGraph passes only completion signals through Eino. AllPredecessor
// runs eagerly, including for a join with edges from different depths.
func RunTaskGraph(ctx context.Context, p workflow.TaskPlan, g *workflow.TaskGraph, run func(context.Context, string)) error {
	type signal = map[string]bool
	graph := compose.NewGraph[signal, signal]()
	for _, task := range p.Tasks {
		id := task.ID
		if err := graph.AddLambdaNode("task-"+id, compose.InvokableLambda(func(ctx context.Context, _ signal) (signal, error) {
			run(ctx, id)
			return signal{id: true}, nil
		})); err != nil {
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
	if err := graph.AddEdge("task-"+g.Final, compose.END); err != nil {
		return err
	}
	runner, err := graph.Compile(ctx, compose.WithNodeTriggerMode(compose.AllPredecessor))
	if err != nil {
		return err
	}
	_, err = runner.Invoke(ctx, signal{})
	return err
}
