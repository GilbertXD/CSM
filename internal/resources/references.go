package resources

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/GilbertXD/CSM/internal/workflow"
)

// Scan the same on-disk names used by instances and Runs, including legacy
// instance definitions. A corrupt or oversized record is never proof of absence.
func scanReferences(idx storeIndex, instancesDir, stateDir, filterID string, selected *Version) ([]ReferenceInfo, ScanScope) {
	scope := ScanScope{ScannedRoots: []string{}, UnknownScopes: []string{
		"Custom --instances-dir or --state-dir roots outside the scanned roots are not inspected.",
	}}
	refs := []ReferenceInfo{}
	scan := func(kind, dir string, names ...string) {
		if dir == "" {
			return
		}
		fail := func(err error) { scope.ScanErrors = append(scope.ScanErrors, kind+"s: "+err.Error()) }
		root, err := filepath.Abs(dir)
		if err != nil {
			fail(err)
			return
		}
		scope.ScannedRoots = append(scope.ScannedRoots, kind+"s:"+root)
		entries, err := os.ReadDir(root)
		if errors.Is(err, fs.ErrNotExist) {
			return
		}
		if err != nil {
			fail(err)
			return
		}
		for _, e := range entries {
			if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			for _, name := range names {
				path := filepath.Join(root, e.Name(), name)
				data, err := readSingleRegularFile(path, 64<<20)
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				if err != nil {
					fail(fmt.Errorf("%s/%s: %w", e.Name(), name, err))
					continue
				}
				bindings, status, err := extractResourceRefs(data)
				if err != nil {
					fail(fmt.Errorf("%s/%s: %w", e.Name(), name, err))
					continue
				}
				for _, r := range bindings {
					if filterID != "" && r.ID != filterID {
						continue
					}
					if r.SHA256 == "" {
						if v, ok := idx.Resources[r.ID].Version(r.Version); ok {
							r.Version, r.SHA256 = v.Version, v.SHA256
						}
					}
					if selected != nil && ((r.Version != 0 && r.Version != selected.Version) || (r.SHA256 != "" && r.SHA256 != selected.SHA256)) {
						continue
					}
					refs = append(refs, ReferenceInfo{Kind: kind, ID: e.Name(), Version: r.Version, Digest: r.SHA256, Active: kind == "instance" || !status.IsTerminal(), Root: root})
				}
			}
		}
	}
	scan("instance", instancesDir, "config.json", "instance.json")
	scan("run", stateDir, "run.json")
	return refs, scope
}

func extractResourceRefs(data []byte) ([]workflow.ResourceRef, workflow.Status, error) {
	var doc map[string]any
	if err := jsonv2.Unmarshal(data, &doc); err != nil || doc == nil {
		return nil, "", errors.New("invalid JSON object in resource reference scan")
	}
	status, _ := doc["status"].(string)
	var refs []workflow.ResourceRef
	seen := map[workflow.ResourceRef]bool{}
	// Run metadata can contain several archived graphs, each with declared
	// references and resolved bindings. Check both, without trusting either.
	var walk func(any) error
	walk = func(v any) error {
		switch node := v.(type) {
		case map[string]any:
			for k, x := range node {
				if k != "resource_refs" && k != "pinned_resources" {
					if err := walk(x); err != nil {
						return err
					}
					continue
				}
				raw, err := json.Marshal(x)
				var group []workflow.ResourceRef
				if err != nil || json.Unmarshal(raw, &group) != nil {
					return errors.New("invalid resource reference list")
				}
				for _, r := range group {
					if _, _, err := ParseID(r.ID); err != nil || r.Version < 0 || r.SHA256 != "" && !digestPattern.MatchString(r.SHA256) {
						return errors.New("invalid resource reference")
					}
					if !seen[r] {
						seen[r] = true
						refs = append(refs, r)
					}
				}
			}
		case []any:
			for _, child := range node {
				if err := walk(child); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(doc); err != nil {
		return nil, "", err
	}
	// Map traversal is unordered. The same snapshot must give a stable preview.
	slices.SortFunc(refs, func(a, b workflow.ResourceRef) int {
		if a.ID != b.ID {
			return strings.Compare(a.ID, b.ID)
		}
		if a.Version != b.Version {
			return a.Version - b.Version
		}
		return strings.Compare(a.SHA256, b.SHA256)
	})
	return refs, workflow.Status(status), nil
}
