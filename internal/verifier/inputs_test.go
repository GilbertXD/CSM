package verifier

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPinnedInputIdentityAndTamper(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(t.TempDir(), "fixture.json")
	pin := func(text string) CommandSpec {
		t.Helper()
		if err := os.WriteFile(source, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		commands := []CommandSpec{{ID: "contract", Kind: KindCustom, Argv: []string{"cat", source}, InputArgs: []int{1}}}
		if err := PinInputs(root, commands); err != nil {
			t.Fatal(err)
		}
		return commands[0]
	}
	a, b, c := pin("one"), pin("one"), pin("two")
	if a.Argv[1] == source || a.Argv[1] != b.Argv[1] || a.Argv[1] == c.Argv[1] {
		t.Fatal("unstable input identity")
	}
	if err := os.Remove(source); err != nil {
		t.Fatal(err)
	}
	if err := CheckInputs([]CommandSpec{a, c}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(a.Argv[1], 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a.Argv[1], []byte("drift"), 0600); err != nil {
		t.Fatal(err)
	}
	if CheckInputs([]CommandSpec{a}) == nil {
		t.Fatal("accepted altered input")
	}
	if err := os.Remove(c.Argv[1]); err != nil {
		t.Fatal(err)
	}
	if CheckInputs([]CommandSpec{c}) == nil {
		t.Fatal("accepted missing input")
	}
}
