package executor_test

import (
	"github.com/GilbertXD/CSM/internal/executor"
	"os"
	"path/filepath"
	"testing"
)

func TestExtractSecretValuesAndRedactLaunchEnv(t *testing.T) {
	dir := t.TempDir()
	jsonPath := filepath.Join(dir, "auth.json")
	if err := os.WriteFile(jsonPath, []byte(`{"provider":{"token":"auth-token","nested":["nested-value",{"refresh":"refresh-token"}]},"alias":"auth-token","unset":"","number":42}`), 0o600); err != nil {
		t.Fatal(err)
	}
	redactor, err := executor.NewLaunchRedactor(map[string]string{"LABEL": "launch-secret", "PIN": "713892"}, jsonPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := redactor.String("auth-token nested-value refresh-token launch-secret LABEL"); got != "[REDACTED] [REDACTED] [REDACTED] [REDACTED] LABEL" {
		t.Fatalf("redacted output = %q", got)
	}
	out := redactor.AgentOutput(executor.AgentOutput{Structured: []byte(`{"pin":713892}`)})
	if got := string(out.Structured); got != `{"pin":"[REDACTED]"}` {
		t.Fatalf("redacted structured output = %q", got)
	}

}
