package plugin_test

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/sdk/go/plugin"
)

func TestRunCLIClosesInheritedOutputOnLeaderExit(t *testing.T) {
	const helper = "-test.run=^TestRunCLIClosesInheritedOutputOnLeaderExit$"
	switch os.Getenv("SDK_CLI_PIPE_TEST") {
	case "leader":
		cmd := exec.Command(os.Args[0], helper)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		cmd.Env = append(os.Environ(), "SDK_CLI_PIPE_TEST=worker")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		_ = cmd.Process.Release()
		_, _ = os.Stdout.WriteString("worker started\n")
		return
	case "worker":
		time.Sleep(30 * time.Second)
		return
	}
	result, err := plugin.RunCLI(t.Context(), plugin.RunCLIOptions{
		Path: os.Args[0], Args: []string{helper},
		Env:     append(os.Environ(), "SDK_CLI_PIPE_TEST=leader"),
		Timeout: 10 * time.Second,
	})
	if err != nil || !strings.Contains(result.StdoutTail, "worker started") {
		t.Fatalf("output pipes held after CLI exit or output lost: %+v, %v", result, err)
	}
}
