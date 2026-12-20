package auth_test

import (
	"testing"

	"github.com/GilbertXD/CSM/sdk/go/auth"
)

func TestPowerShellLoginHint(t *testing.T) {
	const home = `C:\A user's profile\$token $(echo demo)`
	for _, template := range []string{
		"example --home {{auth_home}}", `example --home "<auth_home>"`, "example --home '{{auth_home}}'",
	} {
		if got := auth.RenderIsolatedLoginCommand(template, home); got != `example --home 'C:\A user''s profile\$token $(echo demo)'` {
			t.Errorf("login hint = %q", got)
		}
	}
	if got := auth.RenderIsolatedLoginCommand("HOME={{auth_home}} example", home); got != "" {
		t.Errorf("POSIX assignment was rendered for PowerShell: %q", got)
	}
}
