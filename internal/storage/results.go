package storage

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/GilbertXD/CSM/sdk/go/hostfs"
)

// ResultRef binds the content and its origin. A snapshot is published before
// its reference is committed in run.json. An orphan cannot grant eligibility.
type ResultRef struct {
	Graph   int    `json:"graph_id"`
	Node    string `json:"node_id"`
	Version int    `json:"version"`
	SHA     string `json:"sha256"`
}
type snapshot struct {
	Run     string
	Graph   int
	Node    string
	Version int
	Output  executor.AgentOutput
}

const maxSnapshot = 25 << 20

func (s *Store) SaveResult(run string, graph int, node string, version int, body executor.AgentOutput) (ResultRef, error) {
	var ref ResultRef
	dir, err := s.RunDir(run)
	if err != nil {
		return ref, err
	}
	if graph < 1 || version < 1 || workflow.ValidateRunID(node) != nil || len(body.Text)+len(body.Structured) > 4<<20 {
		return ref, errors.New("invalid result identity or size")
	}
	data, err := json.Marshal(snapshot{run, graph, node, version, body})
	if err != nil || len(data) > maxSnapshot {
		return ref, errors.New("invalid snapshot")
	}
	dir = filepath.Join(dir, "results")
	if err = ensurePrivateDir(dir); err != nil {
		return ref, err
	}
	ref = ResultRef{graph, node, version, digest(data)}
	// Run lock serializes writers. Never replace an existing object.
	if _, err = os.Lstat(filepath.Join(dir, ref.SHA)); os.IsNotExist(err) {
		err = writeAtomic(dir, ref.SHA, data)
	} else if err == nil {
		_, err = s.LoadResult(run, ref)
	}
	return ref, err
}

func (s *Store) LoadResult(run string, ref ResultRef) (executor.AgentOutput, error) {
	var sn snapshot
	dir, err := s.RunDir(run)
	if err != nil {
		return sn.Output, err
	}
	dir = filepath.Join(dir, "results")
	if checkPrivateDir(dir) != nil || len(ref.SHA) != 64 || filepath.Base(ref.SHA) != ref.SHA {
		return sn.Output, errors.New("invalid snapshot path")
	}
	path := filepath.Join(dir, ref.SHA)
	info, err := os.Lstat(path)
	if err != nil || !hostfs.PrivateFile(path, info) || info.Size() > maxSnapshot {
		return sn.Output, errors.New("missing or unsafe result snapshot")
	}
	data, err := readRegularFile(path)
	if err != nil || digest(data) != ref.SHA || json.Unmarshal(data, &sn) != nil || sn.Run != run || sn.Graph != ref.Graph || sn.Node != ref.Node || sn.Version != ref.Version {
		return executor.AgentOutput{}, errors.New("result integrity or identity mismatch")
	}
	return sn.Output, nil
}
