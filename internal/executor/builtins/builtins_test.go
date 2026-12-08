package builtins

import (
	"reflect"
	"testing"

	"github.com/GilbertXD/CSM/internal/executor/registry"
)

func TestBuiltins(t *testing.T) {
	r := NewRegistry()
	if names := r.Names(); !reflect.DeepEqual(names, []string{"codex", "fake"}) {
		t.Fatalf("unexpected built-in executors %v", names)
	}
	for _, reg := range r.List() {
		t.Run(reg.Name, func(t *testing.T) {
			config, err := reg.ValidateConfig(reg.DefaultConfig())
			if err != nil {
				t.Fatal(err)
			}
			ex, err := reg.Build(config, registry.BuildOptions{InstanceName: "test-instance"})
			if err != nil {
				t.Fatal(err)
			}
			if ex.Name() != reg.Name || ex.Capabilities() != reg.Capabilities {
				t.Fatalf("registry metadata differs from built instance %q: %+v", ex.Name(), ex.Capabilities())
			}
		})
	}
}
