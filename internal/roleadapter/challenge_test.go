package roleadapter

import (
	"strings"
	"testing"
)

func TestTaskChallengeBinding(t *testing.T) {
	raw := `{"task_id":"api","plan_revision":2,"claim":"missing interface","evidence":["contract.md"],"proposal":"specify the interface","impact":["api"]}`
	if _, err := ParseChallenge([]byte(raw), "api", 2); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		strings.Replace(raw, "api", "client", 1),
		strings.Replace(raw, "2", "1", 1),
		strings.Replace(raw, "contract.md", " ", 1),
		strings.Replace(raw, "{", `{"task_id":"api",`, 1),
		strings.Replace(raw, "{", `{"command":"untrusted",`, 1),
	} {
		if _, err := ParseChallenge([]byte(bad), "api", 2); err == nil {
			t.Fatal("accepted malformed or stale challenge")
		}
	}
}
