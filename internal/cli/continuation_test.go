package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/GilbertXD/CSM/internal/executor"
)

const continuedAPI = `{"id":"api","executor":"fake","role":"builder","task":"extend","outputs":["server/"],"imports":[{"graph_id":1,"node_id":"seed","version":1,"kind":"git","session":"require"}]}`

func seedGraph(t *testing.T) (*planFixture, planView) {
	f := newPlanFixture(t)
	f.probe.write = func(_ string, n int, req executor.ExecuteRequest) error {
		return os.WriteFile(filepath.Join(req.Workspace, "seed"), []byte("A"), 0600)
	}
	a := f.call(10, "run", "--hold", "--delivery", "engineering", "--workspace", f.repo, "--plan", writeResponseFile(t, `{"version":3,"tasks":[{"id":"seed","role":"builder","task":"seed","executor":"fake"}]}`))
	if worktreeFixtureGit(t, f.repo, "show", a.Results["seed"].Commit+":seed") != "A" {
		t.Fatal("missing seed")
	}
	f.probe.write = writeModule
	return f, a
}

// A21. A verification repair continues B, but the graph-local base remains A.
func TestP8ContinuedRepairs(t *testing.T) {
	f, a := seedGraph(t)
	sha := a.Results["seed"].Commit
	f.probe.write = func(name string, n int, req executor.ExecuteRequest) error {
		if err := writeModule(name, n, req); err != nil {
			return err
		}
		if n == 2 {
			return os.WriteFile(filepath.Join(req.Workspace, "server/value.txt"), []byte("bad"), 0600)
		}
		return nil
	}
	spec := writeResponseFile(t, `[{"id":"api-tests","kind":"custom","argv":["cmp","expected.txt","server/value.txt"]}]`)
	plan := writeResponseFile(t, `{"version":3,"verification":{"checks":[{"id":"api-tests","targets":["api"]}]},"tasks":[`+continuedAPI+`,
 {"id":"verify","role":"verifier","depends_on":["api"],"checks":["api-tests"]},
 {"id":"review","role":"reviewer","executor":"external","depends_on":["api","verify"],"task":"review"}]}`)
	b := f.resume(10, a, "next", "--graph", "1", "--plan-file", plan, "--verify-spec", spec)
	if len(f.probe.calls) != 3 || len(b.Checks) != 2 || b.Interrupt.Kind != "review_required" || b.Attempts[2].Base != b.Attempts[1].Commit || b.Attempts[1].Session != "continue" || b.Attempts[2].Session != "continue" {
		t.Fatal(b.Attempts, b.Interrupt)
	}
	f.resume(1, b, "revise", "--feedback", "invalid", "--target", "api", "--rollback-to", "cp-001")
	c := f.resume(10, b, "revise", "--feedback", "add note", "--target", "api", "--rollback-to", "base")
	if len(f.probe.calls) != 4 || c.Attempts[3].Base != sha || c.Attempts[3].Session != "new" || worktreeFixtureGit(t, f.repo, "rev-parse", c.Results["api"].Commit+"^") != sha || len(c.Trees) != 1 || c.Trees[0].Base != sha {
		t.Fatal(c.Attempts)
	}
	d := f.resume(10, c, "approve")
	if f.finish(0, d).Delivery.FinalCommit != c.Results["api"].Commit || worktreeFixtureGit(t, f.repo, "show", sha+":seed") != "A" {
		t.Fatal("incorrect commit")
	}
}

// A22. A pin is an input even after another task advances the checkout.
func TestP8SharedImport(t *testing.T) {
	const fresh = `{"id":"other","role":"builder","executor":"fake","task":"other","imports":[{"graph_id":1,"node_id":"seed","version":1,"kind":"git"}]}`
	for _, tc := range []struct {
		order    string
		parallel int
	}{{continuedAPI + "," + fresh, 1}, {fresh + "," + continuedAPI, 1}, {continuedAPI + "," + fresh, 2}} {
		t.Run(fmt.Sprint(tc.parallel), func(t *testing.T) {
			f, a := seedGraph(t)
			if tc.parallel == 2 {
				f.probe.overlap = make(chan struct{})
			}
			b := f.resume(10, a, "next", "--graph", "1", "--plan-file", writeResponseFile(t, fmt.Sprintf(`{"version":3,"max_parallel":%d,"tasks":[%s]}`, tc.parallel, tc.order)))
			if len(f.probe.calls) != 3 || f.probe.peak != tc.parallel || len(b.Trees) != 2 || b.Results["api"].Source != 0 || b.Results["other"].Source != 1 {
				t.Fatal(b.Attempts)
			}
			for _, id := range []string{"api", "other"} {
				if worktreeFixtureGit(t, f.repo, "rev-parse", b.Results[id].Commit+"^") != a.Results["seed"].Commit {
					t.Fatal("incorrect input")
				}
			}
			if f.probe.calls[1].Workspace == f.probe.calls[2].Workspace {
				t.Fatal("shared writable checkout")
			}
			ref := a.Trees[0].Refs[0]
			worktreeFixtureGit(t, f.repo, "update-ref", ref.Ref, a.Base)
			f.nextGraph(1, b, "["+fresh+"]")
			if len(f.probe.calls) != 3 {
				t.Fatal("accepted corrupt pin")
			}
		})
	}
}

// A23. A rejected boundary must leave the old interrupt and checkout intact.
func TestP8InheritedBoundary(t *testing.T) {
	f, a := seedGraph(t)
	b := f.nextGraph(10, a, "["+continuedAPI+"]")
	dirty := filepath.Join(f.probe.calls[0].Workspace, "unconfirmed")
	writeWorktreeFixtureFile(t, dirty, "unsaved")
	const plain = `[{"id":"other","executor":"fake","task":"unrelated"}]`
	f.nextGraph(1, b, plain)
	data, err := os.ReadFile(dirty)
	if err != nil || string(data) != "unsaved" || len(f.probe.calls) != 2 || readPlanState(t, b.ID).Interrupt.ID != b.Interrupt.ID {
		t.Fatal("boundary consumed or lost edits")
	}
	if err = os.Remove(dirty); err != nil {
		t.Fatal(err)
	}
	f.probe.write = nil
	if f.nextGraph(10, b, plain).Revision != 3 || len(f.probe.calls) != 3 {
		t.Fatal("could not resubmit")
	}
}
