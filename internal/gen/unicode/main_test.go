package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// realUCD is the checked-in UCD, read once; tests must not change it.
var realUCD = sync.OnceValues(func() (*ucd, error) { return readUCD("testdata/UnicodeData-3.2.0.txt.gz") })

func testUCD(t *testing.T) *ucd {
	t.Helper()
	u, err := realUCD()
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// copyTestdata copies testdata/ to a temporary directory, applying edit (file
// name -> new content, nil to remove the file).
func copyTestdata(t *testing.T, edit map[string][]byte) string {
	t.Helper()
	dir := t.TempDir()
	ents, err := os.ReadDir("testdata")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		b, err := os.ReadFile(filepath.Join("testdata", e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if nb, ok := edit[e.Name()]; ok {
			if nb == nil {
				continue
			}
			b = nb
		}
		if err := os.WriteFile(filepath.Join(dir, e.Name()), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// TestGolden regenerates the tables from the checked-in measurements: they
// must come out exactly as checked in.
func TestGolden(t *testing.T) {
	out := filepath.Join(t.TempDir(), "unicode_tables.go")
	var stderr bytes.Buffer
	if err := command([]string{"-testdata", "testdata", "-o", out}, &stderr); err != nil {
		t.Fatalf("%v\n%s", err, stderr.String())
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("../../../hfsplus/unicode_tables.go")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("generated tables differ from hfsplus/unicode_tables.go; run go run ./internal/gen/unicode")
	}
	if !strings.Contains(stderr.String(), "conversion: model reproduces") {
		t.Errorf("report missing from stderr:\n%s", stderr.String())
	}
}

func TestCommandErrors(t *testing.T) {
	tmp := t.TempDir()
	for _, c := range []struct {
		name string
		args []string
		want string
	}{
		{"bad flag", []string{"-nosuch"}, "flag provided but not defined"},
		{"no ucd", []string{"-testdata", tmp}, "UnicodeData-3.2.0.txt.gz"},
		{"unwritable output", []string{"-testdata", "testdata", "-o", filepath.Join(tmp, "no", "such.go")}, "such.go"},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := command(c.args, io.Discard)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("command(%q) = %v, want error containing %q", c.args, err, c.want)
			}
		})
	}
	var stderr bytes.Buffer
	if err := command([]string{"-h"}, &stderr); err != nil || !strings.Contains(stderr.String(), "-measure") {
		t.Errorf("-h: %v, usage %q", err, stderr.String())
	}
}

func TestCommandMeasure(t *testing.T) {
	// The scratch directory cannot be made: fails before measuring, on any OS.
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	if err := command([]string{"-testdata", "testdata", "-measure"}, io.Discard); err == nil {
		t.Error("-measure with an unusable TMPDIR succeeded")
	}
	if runtime.GOOS == "darwin" {
		t.Skip("would measure the kernel")
	}
	t.Setenv("TMPDIR", t.TempDir())
	for _, args := range [][]string{{"-measure"}, {"-measure", "-work", t.TempDir()}} {
		err := command(append([]string{"-testdata", "testdata"}, args...), io.Discard)
		if err == nil || !strings.Contains(err.Error(), "needs macOS") {
			t.Errorf("%q: %v, want the needs-macOS error", args, err)
		}
	}
}

func TestMainExits(t *testing.T) {
	args, ex := os.Args, exit
	defer func() { os.Args, exit = args, ex }()
	code := -1
	exit = func(c int) { code = c }
	os.Args = []string{"unicode", "-testdata", t.TempDir()}
	stderr := os.Stderr
	os.Stderr, _ = os.Open(os.DevNull)
	main()
	os.Stderr.Close()
	os.Stderr = stderr
	if code != 1 {
		t.Errorf("main with a missing UCD exited %d, want 1", code)
	}
}

func TestGenerateErrors(t *testing.T) {
	u := testUCD(t)
	out := func() string { return filepath.Join(t.TempDir(), "out.go") }
	t.Run("measurements", func(t *testing.T) {
		if err := generate(u, t.TempDir(), out(), io.Discard); err == nil {
			t.Error("generate without measurements succeeded")
		}
	})
	t.Run("verification", func(t *testing.T) {
		facts, err := os.ReadFile("testdata/facts.tsv")
		if err != nil {
			t.Fatal(err)
		}
		dir := copyTestdata(t, map[string][]byte{"facts.tsv": append(facts, "create\tcolon\tstored 0061 0062\n"...)})
		o := out()
		var stderr bytes.Buffer
		err = generate(u, dir, o, &stderr)
		if err == nil || !strings.Contains(err.Error(), "1 verification failures") || !strings.Contains(stderr.String(), "FAIL: fact colon") {
			t.Errorf("generate = %v\n%s", err, stderr.String())
		}
		if _, err := os.Stat(o); err == nil {
			t.Error("output written despite failures")
		}
	})
	t.Run("license", func(t *testing.T) {
		dir := copyTestdata(t, map[string][]byte{"UNICODE-LICENSE.txt": nil})
		if err := generate(u, dir, out(), io.Discard); err == nil {
			t.Error("generate without the license succeeded")
		}
	})
	t.Run("emit", func(t *testing.T) {
		// A NUL in the header comment is not Go source.
		dir := copyTestdata(t, map[string][]byte{"meta.tsv": []byte("date\t2026\x00\n")})
		if err := generate(u, dir, out(), io.Discard); err == nil || !strings.Contains(err.Error(), "NUL") {
			t.Errorf("generate = %v, want a format error", err)
		}
	})
}
