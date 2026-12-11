package executor

import (
	"github.com/GilbertXD/CSM/sdk/go/auth"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
)

// Redactor adapts SDK credential redaction to Core's output type.
type Redactor struct{ auth.Redactor }

func NonSensitiveEnvNames(env map[string]string) []string { return auth.NonSensitiveEnvNames(env) }

func NewRedactor(env map[string]string) Redactor { return Redactor{auth.NewRedactorFromEnv(env)} }

func NewRedactorForValues(secrets []string) Redactor {
	return Redactor{auth.NewRedactorForValues(secrets)}
}

func NewLaunchRedactor(launchEnv map[string]string, authSource string) (Redactor, error) {
	redactor, err := auth.NewLaunchRedactor(launchEnv, authSource)
	return Redactor{redactor}, err
}

func (r Redactor) AgentOutput(out AgentOutput) AgentOutput {
	return AgentOutput(r.Redactor.AgentOutput(cepp.AgentOutput(out)))
}
