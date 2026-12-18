package pluginhost

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
)

func TestStagedAuthLifecycle(t *testing.T) {
	for _, scenario := range []string{"success", "exit", "timeout", "model"} {
		t.Run(scenario, func(t *testing.T) {
			req := fixtureRequest(t)
			auth := filepath.Join(req.Dirs.SessionDataDir, "auth.json")
			must(t, os.WriteFile(auth, []byte("obsolete"), 0600))
			state := filepath.Join(req.Dirs.SessionDataDir, "state")
			meta := hostFixtureMetadata()
			meta.EnvironmentContract.SessionAuthFiles = []string{"auth.json"}
			ready := cepp.InspectLocalResult{AuthPrerequisites: hostFixturePrerequisites(cepp.AuthNone, true), EffectiveConfig: meta.DefaultConfig}
			reply := cepp.ExecuteRunResult{OK: new(true), ErrorDetail: cepp.ErrorDetail{Outcome: cepp.OutcomeCompleted, FailureKind: cepp.FailureNone}, Output: &cepp.AgentOutput{Text: "ok"}, Reported: &cepp.ExecutionReport{}}
			before := "test ! -e " + shellQuote(auth) + " || exit 9\nprintf token > " + shellQuote(auth) + "\nprintf keep > " + shellQuote(state) + "\n"
			switch scenario {
			case "exit":
				before += "exit 8\n"
			case "timeout":
				before += "sleep 5\n"
				req.Policy.Timeout = 750 * time.Millisecond
			case "model":
				req.Policy.Model = "unavailable-model"
				reply.OK = new(false)
				reply.Output = nil
				reply.ErrorDetail = cepp.ErrorDetail{Outcome: cepp.OutcomeFailed, FailureKind: cepp.FailureExecutionError, Message: "The model is not supported when using Codex with a ChatGPT account.", Retryable: true}
			}
			reg, _ := installHostFixture(t, meta, hostFixtureReply(t, cepp.MethodInspectLocal, ready, "")+hostFixtureReply(t, cepp.MethodExecuteRun, reply, before))
			result, err := buildExecutor(t, reg, meta.DefaultConfig).Execute(t.Context(), req)
			if (err == nil) != (scenario == "success") {
				t.Fatalf("unexpected outcome %v", err)
			}
			if scenario == "model" && (result.FailureKind != executor.FailureModelUnavailable || result.Retryable || !strings.Contains(err.Error(), "CLI default")) {
				t.Fatal("lost model diagnostic")
			}
			assertMissing(t, auth)
			_, err = os.Stat(state)
			must(t, err)
		})
	}
}

func TestAbandonedAuthDoesNotFollowLinks(t *testing.T) {
	root := t.TempDir()
	must(t, os.Chmod(root, 0700))
	path := filepath.Join(root, "executors", "example", "sessions", "env-001")
	must(t, os.MkdirAll(path, 0700))
	outside := t.TempDir()
	secret := filepath.Join(outside, "auth.json")
	must(t, os.WriteFile(secret, []byte("personal"), 0600))
	must(t, os.Symlink(outside, filepath.Join(path, "home")))
	if err := ClearAbandonedAuth(root, "example", "env-001", []string{"home/auth.json"}); err == nil {
		t.Fatal("followed linked home")
	}
	_, err := os.Stat(secret)
	must(t, err)
	must(t, os.WriteFile(filepath.Join(path, "auth.json"), []byte("copy"), 0600))
	other := filepath.Join(filepath.Dir(path), "env-002")
	must(t, os.Mkdir(other, 0700))
	must(t, os.WriteFile(filepath.Join(other, "auth.json"), []byte("unrelated"), 0600))
	must(t, ClearAbandonedAuth(root, "example", "env-001", []string{"auth.json"}))
	assertMissing(t, filepath.Join(path, "auth.json"))
	_, err = os.Stat(filepath.Join(other, "auth.json"))
	must(t, err)
}
