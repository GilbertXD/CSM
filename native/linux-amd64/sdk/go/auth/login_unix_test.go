//go:build unix

package auth_test

import (
	"os/exec"
	"testing"

	"github.com/GilbertXD/CSM/sdk/go/auth"
)

func TestIsolatedLoginHintQuotesLiteralPath(t *testing.T) {
	const home = "/tmp/home $(unexpected) ' `example`"
	for _, template := range []string{
		"printf '%s' <auth_home>",
		"printf '%s' \"{{auth_home}}\"",
		"printf '%s' '<auth_home>'",
	} {
		hint := auth.RenderIsolatedLoginCommand(template, home)
		out, err := exec.CommandContext(t.Context(), "/bin/sh", "-c", hint).CombinedOutput()
		if err != nil || string(out) != home {
			t.Fatalf("template %q: rendered %q, output %q, error %v", template, hint, out, err)
		}
	}
}
