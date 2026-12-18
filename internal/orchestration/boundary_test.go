package orchestration

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestEinoImportBoundary(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "go", "list", "-buildvcs=false", "-json", "./...")
	cmd.Dir = "../.."
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list failed: %v\n%s", err, &stderr)
	}
	decoder := json.NewDecoder(bytes.NewReader(output))
	for {
		var pkg struct {
			ImportPath                         string
			Imports, TestImports, XTestImports []string
		}
		if err := decoder.Decode(&pkg); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		const module = "github.com/GilbertXD/CSM/internal/"
		inExecutor := pkg.ImportPath == module+"executor" || strings.HasPrefix(pkg.ImportPath, module+"executor/")
		inWorkspace := pkg.ImportPath == module+"workspace" || strings.HasPrefix(pkg.ImportPath, module+"workspace/")
		for _, imported := range slices.Concat(pkg.Imports, pkg.TestImports, pkg.XTestImports) {
			isEino := imported == "github.com/cloudwego/eino" || strings.HasPrefix(imported, "github.com/cloudwego/eino/")
			isWorkflow := imported == module+"workflow" || strings.HasPrefix(imported, module+"workflow/")
			if isEino && pkg.ImportPath != module+"orchestration" || (inExecutor || inWorkspace) && isWorkflow {
				t.Errorf("%s imports %s", pkg.ImportPath, imported)
			}
		}
	}
}

func TestProductionExecutorDependencyBoundary(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "go", "list", "-buildvcs=false", "-deps", "./cmd/csm")
	cmd.Dir = "../.."
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list -deps ./cmd/csm failed: %v\n%s", err, &stderr)
	}
	const executorPrefix = "github.com/GilbertXD/CSM/internal/executor/"
	const sdkPrefix = "github.com/GilbertXD/CSM/sdk/go/"
	for _, path := range strings.Fields(string(output)) {
		if path == "cepp-store-test-plugin" || strings.Contains(path, "/testplugin/") {
			t.Errorf("cmd/csm depends on %s", path)
		}
		if relative, ok := strings.CutPrefix(path, sdkPrefix); ok {
			name, _, _ := strings.Cut(relative, "/")
			if name == "plugintest" || name == "examples" {
				t.Errorf("cmd/csm depends on %s", path)
			}
		}
		relative, ok := strings.CutPrefix(path, executorPrefix)
		if !ok {
			continue
		}
		name, _, _ := strings.Cut(relative, "/")
		switch name {
		case "codex", "daphnis", "teststub", "testplugin":
			t.Errorf("cmd/csm depends on %s", path)
		}
	}
}

func TestNoTestSkips(t *testing.T) {
	for _, dir := range []string{"cmd", "internal", "sdk"} {
		err := filepath.WalkDir(filepath.Join("..", "..", dir), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || filepath.Ext(path) != ".go" {
				return nil
			}
			files := token.NewFileSet()
			source, err := parser.ParseFile(files, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			ast.Inspect(source, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if ok {
					if selector, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok {
						switch selector.Sel.Name {
						case "Skip", "Skipf", "SkipNow":
							t.Errorf("%s calls %s", files.Position(call.Pos()), selector.Sel.Name)
						}
					}
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
