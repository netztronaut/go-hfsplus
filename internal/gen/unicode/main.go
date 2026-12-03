// Command unicode generates hfsplus/unicode_tables.go: Apple's HFS+
// decomposition, combining-class and case-folding tables.
//
// The tables are derived from the Unicode 3.2 character database
// (testdata/UnicodeData-3.2.0.txt.gz) and then checked against, and where they
// disagree corrected by, measurements of the macOS kernel's HFS+
// implementation kept in testdata/*.tsv*. With -measure (macOS only) the
// measurements are taken afresh: names are created through POSIX on hdiutil
// images and what the kernel stored is read back from the raw catalog B-tree.
//
// Usage, from the module root:
//
//	go run ./internal/gen/unicode            # regenerate from the checked-in measurements
//	go run ./internal/gen/unicode -measure   # re-measure the kernel first (macOS, a few minutes)
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

func main() {
	if err := command(os.Args[1:], os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "gen/unicode:", err)
		exit(1)
	}
}

// exit is os.Exit; tests replace it.
var exit = os.Exit

// command runs the generator with args (without the program name); the
// report and flag errors go to stderr.
func command(args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("unicode", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		measure  = fs.Bool("measure", false, "measure the running macOS kernel and rewrite testdata/")
		testdata = fs.String("testdata", "internal/gen/unicode/testdata", "measurement and UCD directory")
		out      = fs.String("o", "hfsplus/unicode_tables.go", "output file")
		work     = fs.String("work", "", "scratch directory for disk images (default: a temporary directory)")
	)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	u, err := readUCD(filepath.Join(*testdata, "UnicodeData-3.2.0.txt.gz"))
	if err != nil {
		return err
	}
	if *measure {
		w := *work
		if w == "" {
			w, err = os.MkdirTemp("", "hfsunicode")
			if err != nil {
				return err
			}
			defer os.RemoveAll(w)
		}
		if err := runMeasure(w, *testdata, u); err != nil {
			return err
		}
	}
	return generate(u, *testdata, *out, stderr)
}
