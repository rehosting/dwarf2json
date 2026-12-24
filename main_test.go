package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// compile builds C source to an object file and returns its path.
func compile(t *testing.T, source string, command ...string) string {
	t.Helper()
	if _, err := exec.LookPath(command[0]); err != nil {
		t.Skipf("%s not found", command[0])
	}
	if command[0] == "clang" && command[len(command)-1] == "-gdwarf-5" && goMinorVersion() < 26 {
		t.Skip("debug/dwarf misreads the strings in clang's DWARF 5 before Go 1.26")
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

// goMinorVersion returns the x in Go 1.x, or a large number for unreleased versions.
func goMinorVersion() int {
	minor := 0
	if _, err := fmt.Sscanf(runtime.Version(), "go1.%d", &minor); err != nil {
		return 1000
	}
	return minor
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
		if gccName, ok := gccNames[typ]; ok {
			typ = gccName
		}
		result = append(result, p.Name+" "+typ)
	}
	return result
}

// How GCC spells the types that clang spells differently.
var gccNames = map[string]string{
	"short": "short int", "long": "long int", "long long": "long long int",
	"unsigned long": "long unsigned int",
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
	"powerpc64-big":  {"clang", "--target=powerpc64-linux-gnu", "-mabi=elfv2", "-O2", "-g", "-gdwarf-4"},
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

// address returns the address of a function in the ELF symbol table.
func address(t *testing.T, doc *vtypeJson, name string) uint64 {
	t.Helper()
	if doc.Symbols[name] == nil {
		t.Fatalf("no symbol %s", name)
	}
	return doc.Symbols[name].Address
}

func TestFunctionThatIsAlsoInlined(t *testing.T) {
	forEachCompiler(t, func(t *testing.T, command []string) {
		doc := isf(t, `
			struct file;
			extern int g(int);
			int pad(int x) { return g(x); }
			long read_at(struct file *f, long long pos, char *to, unsigned long n) { return g(pos + n); }
			int caller(int x) { return read_at(0, x, 0, 3) + 1; }
		`, command...)
		expectSignature(t, doc, "read_at", "f ", "pos long long int", "to ", "n long unsigned int")
		fn := doc.Functions["read_at"]
		if fn == nil {
			return
		}
		if name := fn.ReturnType["name"]; name != "long int" && name != "long" {
			t.Errorf("read_at returns %v", fn.ReturnType)
		}
		if want := address(t, doc, "read_at"); fn.Address != want {
			t.Errorf("read_at is at %#x, want %#x", fn.Address, want)
		}
	})
}

func TestStaticFunctionThatIsAlsoInlined(t *testing.T) {
	forEachCompiler(t, func(t *testing.T, command []string) {
		doc := isf(t, `
			extern int g(int);
			static inline int helper(int a, short b) { return g(a + b); }
			int caller(int x) { return helper(x, 3); }
			int (*pointer)(int, short) = helper;
		`, command...)
		if doc.Symbols["helper"] == nil {
			t.Skip("helper was not compiled on its own")
		}
		expectSignature(t, doc, "helper", "a int", "b short int")
	})
}

// A compiler may drop or replace parameters of a static function. The result
// has another name in the symbol table, but not in the DWARF.
func TestChangedCopyIsLeftOut(t *testing.T) {
	doc := isf(t, `
		extern int g(int);
		static __attribute__((noinline)) int sum(int *p, int n) { return g(*p + n) + g(n); }
		int one(int x) { return sum(&x, 7); }
		int two(int x) { return sum(&x, 7) + 1; }
	`, "gcc", "-O2", "-g", "-gdwarf-4")
	if doc.Symbols["sum"] != nil {
		t.Skip("this compiler did not change the function")
	}
	if got := signature(doc, "sum"); got != nil {
		t.Errorf("sum exists only as a changed copy, but has parameters %q", got)
	}
}

func TestFunctionInTwoParts(t *testing.T) {
	for _, version := range []string{"-gdwarf-4", "-gdwarf-5"} {
		doc := isf(t, `
			extern int g(int);
			extern void abort(void);
			int first(int x) { return g(x) + 1; }
			int split(int *a, long b) { if (!a) abort(); return g(*a) + 1; }
		`, "gcc", "-O2", "-g", version)
		if doc.Symbols["split.cold"] == nil {
			t.Skip("this compiler did not split the function")
		}
		expectSignature(t, doc, "split", "a ", "b long int")
		if fn := doc.Functions["split"]; fn != nil && fn.Address != address(t, doc, "split") {
			t.Errorf("split is at %#x, want %#x", fn.Address, address(t, doc, "split"))
		}
	}
}

func TestFunctionDeclaredEarlier(t *testing.T) {
	for _, compiler := range []string{"g++", "clang++"} {
		t.Run(compiler, func(t *testing.T) {
			doc := isf(t, `
				namespace n { long declared(int a, char b); }
				long n::declared(int a, char b) { return a + b; }
			`, compiler, "-x", "c++", "-O2", "-g", "-gdwarf-4")
			expectSignature(t, doc, "declared", "a int", "b char")
		})
	}
}

// A global function must not lose its entry to a static one of the same name.
func TestChooseByTheSymbolTable(t *testing.T) {
	syms := functionSymbols{
		"f": {{address: 0x100, global: true}, {address: 0x200}},
		"d": {{address: 0x900, global: true, descriptor: true}},
	}
	for _, c := range []struct {
		name    string
		inlined bool
		starts  []uint64
		address uint64
		rank    functionRank
	}{
		{"f", false, []uint64{0x100}, 0x100, rankGlobal},
		{"f", true, []uint64{0x100}, 0x100, rankGlobal},
		{"f", false, []uint64{0x200}, 0x200, rankStatic},
		{"f", true, []uint64{0x200}, 0x200, rankInlined},
		{"f", false, []uint64{0x300}, 0x300, rankUnverified},
		{"f", true, []uint64{0x300}, 0x300, rankNone},
		{"f", true, []uint64{0x40, 0x100}, 0x100, rankGlobal},
		{"missing", true, []uint64{0x100}, 0x100, rankNone},
		{"d", true, []uint64{0x100}, 0x100, rankGlobal},
	} {
		fn := &function{name: c.name, symbol: c.name, inlined: c.inlined}
		if address, rank := syms.choose(fn, c.starts); address != c.address || rank != c.rank {
			t.Errorf("%+v: got %#x, rank %d", c, address, rank)
		}
	}
}

// The symbol table has static locals under another name (counter.0), so their
// address comes from the DWARF.
func TestAddressOfStaticLocal(t *testing.T) {
	for _, name := range []string{"clang-dwarf4", "mips-big", "powerpc64-big"} {
		doc := isf(t, `
			int first = 1;
			int count(void) { static int counter = 5; return counter++; }
		`, compilers[name]...)
		var want *vtypeSymbol
		for symbol, sym := range doc.Symbols {
			if symbol != "counter" && strings.Contains(symbol, "counter") {
				want = sym
			}
		}
		if want == nil || want.Address == 0 {
			t.Fatal("cannot tell where counter is")
		}
		if got := address(t, doc, "counter"); got != want.Address {
			t.Errorf("%s: counter is at %#x, want %#x", name, got, want.Address)
		}
	}
}

func TestBaseTypeOfEnums(t *testing.T) {
	forEachCompiler(t, func(t *testing.T, command []string) {
		// The enums come before any variable that uses the integer types.
		doc := isf(t, `
			enum __attribute__((packed)) small { SA, SB = 200 } s = SB;
			enum __attribute__((packed)) small_signed { TA = -1, TB } ts = TA;
			enum plain { PA, PB } p = PB;
			unsigned int u = 1; int i = 1; unsigned char uc = 1; signed char sc = 1;
		`, command...)
		for name, want := range map[string]struct {
			size   int64
			signed bool
		}{"small": {1, false}, "small_signed": {1, true}, "plain": {4, false}} {
			enum := doc.Enums[name]
			base := doc.BaseTypes[enum.Base]
			if base == nil || base.Size != want.size || base.Signed != want.signed || enum.Size != want.size {
				t.Errorf("%s: base type %q (%+v), size %d", name, enum.Base, base, enum.Size)
			}
		}
	})
}

func TestBaseTypeOfEnumWithoutType(t *testing.T) {
	doc := newVtypeJson()
	doc.BaseTypes["pointer"] = &vtypeBaseType{Size: 4, Kind: "int"}
	doc.BaseTypes["unsigned int"] = &vtypeBaseType{Size: 4, Kind: "int"}
	doc.BaseTypes["unsigned char"] = &vtypeBaseType{Size: 1, Kind: "char"}
	doc.BaseTypes["signed char"] = &vtypeBaseType{Size: 1, Kind: "char", Signed: true}
	for _, c := range []struct {
		size  int64
		value int64
		want  string
	}{{4, 1, "unsigned int"}, {1, 1, "unsigned char"}, {1, -1, "signed char"}, {2, 1, "void"}} {
		et := &vtypeEnum{Size: c.size, Constants: map[string]int64{"A": c.value}}
		if got := doc.enumBase(nil, et, 0); got != c.want {
			t.Errorf("%+v: got %q", c, got)
		}
	}
}

// The names come from .debug_str_offsets, which Go read wrongly before 1.26.
func TestNamesInClangDwarf5(t *testing.T) {
	doc := isf(t, "struct named { int a; char b; } v;", compilers["clang-dwarf5"]...)
	st := doc.UserTypes["named"]
	if st == nil || len(st.Fields) != 2 {
		t.Errorf("struct named is wrong or missing: %+v", doc.UserTypes)
	}
}
