package orchestration

import (
	"context"
	"fmt"
	"slices"

	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/cloudwego/eino/compose"
)

// PlanWaves splits each ready set before starting work. A system operation
// runs alone so command verification never observes concurrent Git changes.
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

// RunTaskGraph compiles the dependency layers of one immutable revision.
// Only completion signals pass through Eino. No prompt, session or secret
// enters the graph. Repair and human interrupts live outside the DAG.
func RunTaskGraph(ctx context.Context, waves [][]string, run func(context.Context, string) error) error {
	type signal = map[string]bool
	graph := compose.NewGraph[signal, signal]()
	prev := compose.START
	for i, wave := range waves {
		barrier := fmt.Sprintf("barrier-%d", i)
		if err := graph.AddLambdaNode(barrier, compose.InvokableLambda(func(_ context.Context, done signal) (signal, error) {
			if len(done) != len(wave) {
				return nil, fmt.Errorf("incomplete task group %v", wave)
			}
			for id := range done {
				if !slices.Contains(wave, id) {
					return nil, fmt.Errorf("unexpected task %q", id)
				}
			}
			return signal{}, nil
		})); err != nil {
			return err
		}
		for _, id := range wave {
			key := "task-" + id
			if err := graph.AddLambdaNode(key, compose.InvokableLambda(func(ctx context.Context, _ signal) (signal, error) {
				return signal{id: true}, run(ctx, id)
			})); err != nil {
				return err
			}
			if err := graph.AddEdge(prev, key); err != nil {
				return err
			}
			if err := graph.AddEdge(key, barrier); err != nil {
				return err
			}
		}
		prev = barrier
	}
	if err := graph.AddEdge(prev, compose.END); err != nil {
		return err
	}
	runner, err := graph.Compile(ctx, compose.WithNodeTriggerMode(compose.AllPredecessor))
	if err != nil {
		return err
	}
	_, err = runner.Invoke(ctx, signal{})
	return err
}
