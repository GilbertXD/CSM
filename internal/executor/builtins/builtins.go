// Package builtins registers the executors compiled into CSM.
package builtins

import (
	"github.com/GilbertXD/CSM/internal/executor/codex"
	"github.com/GilbertXD/CSM/internal/executor/daphnis"
	"github.com/GilbertXD/CSM/internal/executor/fake"
	"github.com/GilbertXD/CSM/internal/executor/registry"
)

func NewRegistry() *registry.Registry {
	reg := registry.New()
	for _, adapter := range []registry.Registration{codex.Registration(), daphnis.Registration(), fake.Registration()} {
		if err := reg.Register(adapter); err != nil {
			panic(err)
		}
	}
	return reg
}
