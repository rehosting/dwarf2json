package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
)

// compile builds C source to an object file and returns its path.
func compile(t *testing.T, source string, command ...string) string {
	t.Helper()
	if _, err := exec.LookPath(command[0]); err != nil {
		t.Skipf("%s not found", command[0])
	}
	dir := t.TempDir()
	src, obj := filepath.Join(dir, "t.c"), filepath.Join(dir, "t.o")
	if err := os.WriteFile(src, []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	args := append(command[1:], "-c", src, "-o", obj)
	if out, err := exec.Command(command[0], args...).CombinedOutput(); err != nil {
		t.Skipf("%v cannot build the test: %s", command, out)
	}
	return obj
}

// isf compiles C source and returns the ISF of the object file.
func isf(t *testing.T, source string, command ...string) *vtypeJson {
	t.Helper()
	doc, err := generateLinux(FilesToProcess{{
		FilePath: compile(t, source, command...),
		Extract:  SymTabSymbols | DwarfSymbols | DwarfTypes | ConstantData,
	}})
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

// signature returns the names of a function's parameters and of their types,
// or nil if the function is not in the ISF.
func signature(doc *vtypeJson, name string) []string {
	fn := doc.Functions[name]
	if fn == nil {
		return nil
	}
	result := []string{}
	for _, p := range fn.Parameters {
		typ, _ := p.Type["name"].(string)
		result = append(result, p.Name+" "+typ)
	}
	return result
}

func expectSignature(t *testing.T, doc *vtypeJson, name string, want ...string) {
	t.Helper()
	if want == nil {
		want = []string{}
	}
	if got := signature(doc, name); !reflect.DeepEqual(got, want) {
		t.Errorf("parameters of %s: got %q, want %q", name, got, want)
	}
}

// Every way to build the tests that this machine may have.
var compilers = map[string][]string{
	"gcc-dwarf4":     {"gcc", "-O2", "-g", "-gdwarf-4"},
	"gcc-dwarf5":     {"gcc", "-O2", "-g", "-gdwarf-5"},
	"clang-dwarf4":   {"clang", "-O2", "-g", "-gdwarf-4"},
	"clang-dwarf5":   {"clang", "-O2", "-g", "-gdwarf-5"},
	"mips-big":       {"clang", "--target=mips-linux-gnu", "-O2", "-g", "-gdwarf-4"},
	"powerpc64-big":  {"clang", "--target=powerpc64-linux-gnu", "-O2", "-g", "-gdwarf-4"},
	"mipsel-dwarf5":  {"clang", "--target=mipsel-linux-gnu", "-O2", "-g", "-gdwarf-5"},
	"aarch64-dwarf5": {"clang", "--target=aarch64-linux-gnu", "-O2", "-g", "-gdwarf-5"},
}

func forEachCompiler(t *testing.T, test func(t *testing.T, command []string)) {
	for name, command := range compilers {
		command := command
		t.Run(name, func(t *testing.T) { test(t, command) })
	}
}

func TestParametersOfNestedFunctionTypes(t *testing.T) {
	forEachCompiler(t, func(t *testing.T, command []string) {
		doc := isf(t, `
			void none(void) { typedef void (*cb)(int, long); ((cb)0x1000)(1, 2); }
			void one(int a) { typedef void (*cb)(char, long); ((cb)0x1000)(a, 2); }
		`, command...)
		expectSignature(t, doc, "none")
		expectSignature(t, doc, "one", "a int")
	})
}
