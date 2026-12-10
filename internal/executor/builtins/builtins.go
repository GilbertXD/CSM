// Package builtins registers the executors compiled into CSM.
package builtins

import (
	"github.com/GilbertXD/CSM/internal/executor/fake"
	"github.com/GilbertXD/CSM/internal/executor/registry"
)

func NewRegistry() *registry.Registry {
	reg := registry.New()
	if err := reg.Register(fake.Registration()); err != nil {
		panic(err)
	}
	return reg
}
