package builtins

import (
	"slices"
	"testing"

	"github.com/GilbertXD/CSM/internal/executor/registry"
)

func TestBuiltins(t *testing.T) {
	r := NewRegistry()
	names := r.Names()
	if want := []string{"fake"}; !slices.Equal(names, want) {
		t.Fatalf("built-in executor names = %v, want %v", names, want)
	}
	for _, removed := range []string{"codex", "daphnis"} {
		if _, ok := r.Lookup(removed); ok {
			t.Errorf("removed executor %q is registered", removed)
		}
	}
	list := r.List()
	if len(list) != len(names) {
		t.Fatalf("registry List length %d != Names length %d", len(list), len(names))
	}
	for i, reg := range list {
		if reg.Name != names[i] {
			t.Fatalf("registry List[%d] name %q != Names[%d] %q", i, reg.Name, i, names[i])
		}
		if _, ok := r.Lookup(reg.Name); !ok {
			t.Fatalf("registry Lookup failed for listed executor %q", reg.Name)
		}
		t.Run(reg.Name, func(t *testing.T) {
			if !reg.Simulated {
				t.Errorf("built-in executor %q must be simulated", reg.Name)
			}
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
