package mockagent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"time"

	"github.com/GilbertXD/CSM/internal/workflow"
)

const ExecutorMode = "mock"

type Config struct {
	Planner  AgentConfig `json:"planner"`
	Builder  AgentConfig `json:"builder"`
	Verifier AgentConfig `json:"verifier"`
	Reviewer AgentConfig `json:"reviewer"`
}

// AgentConfig applies the default delay to each call and the default outcome
// to calls without an outcome override, including calls after the script ends.
type AgentConfig struct {
	DelayMS        int64        `json:"delay_ms"`
	DefaultOutcome string       `json:"default_outcome"`
	Calls          []CallConfig `json:"calls"`
}

// CallConfig overrides one call. A nil DelayMS uses the agent's default delay.
type CallConfig struct {
	DelayMS *int64 `json:"delay_ms"`
	Outcome string `json:"outcome"`
	Error   string `json:"error"`
}

// ParseConfig decodes a single JSON object. NewComponents validates its script.
func ParseConfig(data []byte) (Config, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var config *Config
	if err := decoder.Decode(&config); err != nil {
		return Config{}, fmt.Errorf("decode mock config: %w", err)
	}
	if config == nil {
		return Config{}, errors.New("mock config must be a JSON object")
	}
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); err != io.EOF {
		return Config{}, errors.New("mock config must contain a single JSON object")
	}
	return *config, nil
}

// NewComponents creates a fresh script instance for one run. Each agent tracks
// its own calls and the returned agents do not retain references to the config.
func NewComponents(config Config) (workflow.Components, error) {
	planner, err := newScript("planner", config.Planner, "success")
	if err != nil {
		return workflow.Components{}, err
	}
	builder, err := newScript("builder", config.Builder, "success")
	if err != nil {
		return workflow.Components{}, err
	}
	verifier, err := newScript("verifier", config.Verifier, "pass", "fail")
	if err != nil {
		return workflow.Components{}, err
	}
	reviewer, err := newScript("reviewer", config.Reviewer, "approve", "revise", "replan")
	if err != nil {
		return workflow.Components{}, err
	}
	return workflow.Components{
		Planner:      &MockPlanner{script: planner},
		Builder:      &MockBuilder{script: builder},
		Verifier:     &MockVerifier{script: verifier},
		Reviewer:     &MockReviewer{script: reviewer},
		ExecutorMode: ExecutorMode,
		Simulated:    true,
	}, nil
}

func newScript(role string, config AgentConfig, outcomes ...string) (*script, error) {
	defaultOutcome := config.DefaultOutcome
	if defaultOutcome == "" {
		defaultOutcome = outcomes[0]
	}
	defaultDelay, err := delay(config.DelayMS)
	if err != nil {
		return nil, fmt.Errorf("mock %s: %w", role, err)
	}
	if !slices.Contains(outcomes, defaultOutcome) {
		return nil, fmt.Errorf("mock %s: invalid default outcome %q", role, defaultOutcome)
	}
	defaultCall := scriptedCall{delay: defaultDelay, outcome: defaultOutcome}
	result := &script{role: role, defaultCall: defaultCall, calls: make([]scriptedCall, len(config.Calls))}
	for index, configCall := range config.Calls {
		call := defaultCall
		call.errorMessage = configCall.Error
		if configCall.Outcome != "" {
			if !slices.Contains(outcomes, configCall.Outcome) {
				return nil, fmt.Errorf("mock %s call %d: invalid outcome %q", role, index+1, configCall.Outcome)
			}
			call.outcome = configCall.Outcome
		}
		if configCall.DelayMS != nil {
			call.delay, err = delay(*configCall.DelayMS)
			if err != nil {
				return nil, fmt.Errorf("mock %s call %d: %w", role, index+1, err)
			}
		}
		result.calls[index] = call
	}
	return result, nil
}

func delay(milliseconds int64) (time.Duration, error) {
	if milliseconds < 0 || milliseconds > math.MaxInt64/int64(time.Millisecond) {
		return 0, fmt.Errorf("delay_ms out of range: %d", milliseconds)
	}
	return time.Duration(milliseconds) * time.Millisecond, nil
}
