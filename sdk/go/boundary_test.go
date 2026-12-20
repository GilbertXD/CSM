package sdk_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestStandaloneModule(t *testing.T) {
	const module = "github.com/GilbertXD/CSM/sdk/go"
	cmd := exec.Command("go", "list", "-m", "all")
	cmd.Env = append(os.Environ(), "GOWORK=off")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list -m all: %v\n%s", err, output)
	}
	if modules := strings.Fields(string(output)); !slices.Equal(modules, []string{module, "golang.org/x/sys", "v0.29.0"}) {
		t.Fatalf("unexpected SDK module dependencies: %q", modules)
	}
}

func TestSDKSourceBoundary(t *testing.T) {
	err := filepath.WalkDir(".", func(path string, entry fs.DirEntry, err error) error {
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
		for _, spec := range source.Imports {
			name, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return err
			}
			if name == "github.com/GilbertXD/CSM/internal" || strings.HasPrefix(name, "github.com/GilbertXD/CSM/internal/") {
				t.Errorf("%s imports %s", files.Position(spec.Pos()), name)
			}
		}
		ast.Inspect(source, func(node ast.Node) bool {
			if call, ok := node.(*ast.CallExpr); ok {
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
