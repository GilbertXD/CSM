package codex

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"

	"github.com/GilbertXD/CSM/internal/executor"
)

// Structured Outputs requires every declared property to be required.
// Nullable error fields express optional diagnostics in the model schema.
const outputSchema = `{
  "type": "object",
  "additionalProperties": false,
  "properties": {
    "status": {"type": "string", "enum": ["completed", "failed", "blocked"]},
    "summary": {"type": "string"},
    "files_changed": {"type": "array", "items": {"type": "string"}},
    "commands_run": {"type": "array", "items": {"type": "string"}},
    "risks_or_notes": {"type": "array", "items": {"type": "string"}},
    "error_type": {"type": ["string", "null"]},
    "error_detail": {"type": ["string", "null"]}
  },
  "required": ["status", "summary", "files_changed", "commands_run", "risks_or_notes", "error_type", "error_detail"]
}
`

const maxOutputBytes = 4 << 20

func readResult(path string) (string, executor.ReportedOutcome, error) {
	var empty executor.ReportedOutcome
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxOutputBytes {
		return "", empty, errors.New("Codex output.json is missing, non-regular, or too large")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", empty, errors.New("cannot open Codex output.json")
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxOutputBytes+1))
	if err != nil || len(data) > maxOutputBytes {
		return "", empty, errors.New("cannot read bounded Codex output.json")
	}
	var out struct {
		Status       string    `json:"status"`
		Summary      string    `json:"summary"`
		FilesChanged []*string `json:"files_changed"`
		CommandsRun  []*string `json:"commands_run"`
		RisksOrNotes []*string `json:"risks_or_notes"`
		ErrorType    string    `json:"error_type"`
		ErrorDetail  string    `json:"error_detail"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&out); err != nil || decoder.Decode(new(json.RawMessage)) != io.EOF {
		return "", empty, errors.New("Codex output.json must contain a single Builder result object")
	}
	switch out.Status {
	case "completed", "failed", "blocked":
	default:
		return "", empty, errors.New("Codex output.json has a missing or invalid status")
	}
	if strings.TrimSpace(out.Summary) == "" || out.FilesChanged == nil || out.CommandsRun == nil || out.RisksOrNotes == nil {
		return "", empty, errors.New("Codex output.json requires a summary and arrays for files_changed, commands_run, and risks_or_notes")
	}
	report := executor.ReportedOutcome{Summary: out.Summary, ErrorType: out.ErrorType, ErrorDetail: out.ErrorDetail}
	for _, field := range []struct {
		source []*string
		dest   *[]string
	}{
		{out.FilesChanged, &report.FilesChanged},
		{out.CommandsRun, &report.CommandsRun},
		{out.RisksOrNotes, &report.RisksOrNotes},
	} {
		for _, entry := range field.source {
			if entry == nil {
				return "", empty, errors.New("Codex output.json result arrays must contain only strings")
			}
			*field.dest = append(*field.dest, *entry)
		}
	}
	return out.Status, report, nil
}

func classifyTurnTransportFailure(message string, observed executor.ObservedExecution) *executor.ExecutionError {
	if observed.TimedOut || observed.Canceled || !executor.IsTransientUpstreamDiagnostic(message) {
		return nil
	}
	return executor.TransientUpstreamError(message)
}
