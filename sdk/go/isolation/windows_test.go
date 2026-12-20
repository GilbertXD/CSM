//go:build windows

package isolation_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

func TestWindowsPathAndEnvironmentBoundary(t *testing.T) {
	for _, name := range []string{"~/NUL", "~/C:/outside", "~/login:state", "~/a/AUX.txt", "~/.csm.", "~/alias /data", "~/wild*"} {
		if err := isolation.ValidateProtectedHostPaths([]string{name}); err == nil {
			t.Fatalf("accepted Windows alias %q", name)
		}
	}
	home := `C:\Users\临时\private`
	env := isolation.BuildMinimalEnv(home, `C:\Temp`, map[string]string{"Example": "mixed", "EXAMPLE": "upper", "example": "lower"})
	if !slices.Contains(env, "EXAMPLE=upper") {
		t.Fatal("Windows environment collision did not prefer the canonical key")
	}
	if err := isolation.ValidateIsolatedPath(home+`\.EXAMPLE\child`, home, []string{"~/.example"}); err == nil {
		t.Fatal("accepted case alias of protected path")
	}
	extra := map[string]string{
		"Path": "old", "appdata": "old", "userProfile": "old", "Tmp": "old",
		"tEMP": "old", "systemROOT": "old", "localAppData": "old", "cOmSpEc": "old",
	}
	for key := range extra {
		if err := isolation.ValidateEnvVar(key); err == nil {
			t.Errorf("accepted reserved environment key %s", key)
		}
	}
	env = isolation.BuildMinimalEnv(home, `C:\Temp`, extra)
	for _, item := range env {
		if strings.HasSuffix(item, "=old") {
			t.Fatalf("untrusted Windows environment survived: %q", item)
		}
	}
}
