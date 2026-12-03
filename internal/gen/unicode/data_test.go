package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestFormats(t *testing.T) {
	if got := fmtUnits(nil); got != "-" {
		t.Errorf("fmtUnits(nil) = %q", got)
	}
	if got := fmtUnits([]uint16{0x41, 0x300}); got != "0041 0300" {
		t.Errorf("fmtUnits = %q", got)
	}
	if got := fmtRunes(""); got != "-" {
		t.Errorf("fmtRunes(\"\") = %q", got)
	}
	if got := fmtRunes("A\U00010400"); got != "0041 10400" {
		t.Errorf("fmtRunes = %q", got)
	}
	if u, err := parseUnits("-"); err != nil || len(u) != 0 {
		t.Errorf(`parseUnits("-") = %v, %v`, u, err)
	}
	if u, err := parseUnits("0041 0300"); err != nil || !slices.Equal(u, []uint16{0x41, 0x300}) {
		t.Errorf("parseUnits = %v, %v", u, err)
	}
	if s, err := parseRunes("0041 10400"); err != nil || s != "A\U00010400" {
		t.Errorf("parseRunes = %q, %v", s, err)
	}
	for _, s := range []string{"ZZ", "10000"} {
		if _, err := parseUnits(s); err == nil {
			t.Errorf("parseUnits(%q) succeeded", s)
		}
	}
	if _, err := parseRunes("0041 ZZ"); err == nil {
		t.Error("parseRunes of bad hex succeeded")
	}
}

func TestLines(t *testing.T) {
	dir := t.TempDir()
	lines := []string{"# comment", "a\tb", "", "c"}
	for _, name := range []string{"x.tsv", "x.tsv.gz"} {
		p := filepath.Join(dir, name)
		if err := writeLines(p, lines); err != nil {
			t.Fatal(err)
		}
		raw, err := readAllLines(p)
		if err != nil || !slices.Equal(raw, lines) {
			t.Errorf("%s: readAllLines = %q, %v", name, raw, err)
		}
		got, err := readLines(p)
		if err != nil || len(got) != 2 || !slices.Equal(got[0], []string{"a", "b"}) || !slices.Equal(got[1], []string{"c"}) {
			t.Errorf("%s: readLines = %q, %v", name, got, err)
		}
	}
	// gzip output is reproducible: no name, no time.
	a, _ := os.ReadFile(filepath.Join(dir, "x.tsv.gz"))
	writeLines(filepath.Join(dir, "y.tsv.gz"), lines)
	if b, _ := os.ReadFile(filepath.Join(dir, "y.tsv.gz")); string(a) != string(b) {
		t.Error("gzip output differs between runs")
	}

	if err := writeLines(filepath.Join(dir, "no", "x.tsv"), lines); err == nil {
		t.Error("writeLines into a missing directory succeeded")
	}
	notGz := filepath.Join(dir, "plain.gz")
	os.WriteFile(notGz, []byte("plain\n"), 0o644)
	long := filepath.Join(dir, "long.tsv")
	os.WriteFile(long, []byte(strings.Repeat("x", 1<<20+1)), 0o644)
	for _, p := range []string{filepath.Join(dir, "missing.tsv"), notGz, long} {
		if _, err := readLines(p); err == nil {
			t.Errorf("readLines(%s) succeeded", filepath.Base(p))
		}
	}
}

const testUCDText = `0041;LATIN CAPITAL LETTER A;Lu;0;L;;;;;N;;;;0061;
0061;LATIN SMALL LETTER A;Ll;0;L;;;;;N;;;0041;;0041
00A0;NO-BREAK SPACE;Zs;0;CS;<noBreak> 0020;;;;N;NON-BREAKING SPACE;;;;
00C0;LATIN CAPITAL LETTER A WITH GRAVE;Lu;0;L;0041 0300;;;;N;LATIN CAPITAL LETTER A GRAVE;;;00E0;
0300;COMBINING GRAVE ACCENT;Mn;230;NSM;;;;;N;NON-SPACING GRAVE;Varia;;;
too;short
AC00;<Hangul Syllable, First>;Lo;0;L;;;;;N;;;;;
AC02;<Hangul Syllable, Last>;Lo;0;L;;;;;N;;;;;
`

func TestReadUCD(t *testing.T) {
	dir := t.TempDir()
	write := func(name, s string) string {
		p := filepath.Join(dir, name)
		if strings.HasSuffix(name, ".gz") {
			if err := writeLines(p, strings.Split(strings.TrimSuffix(s, "\n"), "\n")); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, name := range []string{"ucd.txt", "ucd.txt.gz"} {
		u, err := readUCD(write(name, testUCDText))
		if err != nil {
			t.Fatal(err)
		}
		if c := u.get(0x41); c.Name != "LATIN CAPITAL LETTER A" || c.Lower != 0x61 || c.Upper != 0 || !c.Defined {
			t.Errorf("%s: U+0041 = %+v", name, c)
		}
		if c := u.get(0x61); c.Upper != 0x41 || c.Title != 0x41 {
			t.Errorf("%s: U+0061 = %+v", name, c)
		}
		if c := u.get(0xA0); !c.Compat || c.Decomp != nil {
			t.Errorf("%s: U+00A0 = %+v", name, c)
		}
		if c := u.get(0xC0); !slices.Equal(c.Decomp, []rune{0x41, 0x300}) || c.Compat {
			t.Errorf("%s: U+00C0 = %+v", name, c)
		}
		if c := u.get(0x300); c.CCC != 230 {
			t.Errorf("%s: U+0300 = %+v", name, c)
		}
		if c := u.get(0xAC01); !c.Defined || c.Name != "<Hangul Syllable, Last>" {
			t.Errorf("%s: U+AC01 = %+v", name, c)
		}
		if c := u.get(0xAC03); c.Defined {
			t.Errorf("%s: U+AC03 = %+v", name, c)
		}
	}
	for name, s := range map[string]string{
		"badcp.txt":     "ZZZZ;X;Lu;0;L;;;;;N;;;;;\n",
		"baddecomp.txt": "00C0;X;Lu;0;L;0041 ZZ;;;;N;;;;;\n",
		"long.txt":      strings.Repeat("x", 1<<16+1) + "\n",
		"notgz.txt.gz":  "plain\n",
	} {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte(s), 0o644)
		if _, err := readUCD(p); err == nil {
			t.Errorf("readUCD(%s) succeeded", name)
		}
	}
	if _, err := readUCD(filepath.Join(dir, "missing.txt")); err == nil {
		t.Error("readUCD of a missing file succeeded")
	}
}

// testFiles is a minimal set of measurement files exercising every line kind.
func testFiles() map[string][]string {
	fold := []string{"#kct CF", "#pre 0061", "#post 0062", "# note", "", "R\t0041\t0043", "0064\t0044\t0064\t0044", "-\t-\t200C"}
	order := []string{"#kct BC", "# note", "", "0041\t0041", "0061\t0061\t0061"}
	return map[string][]string{
		"meta.tsv":      {"date\t2026-09-28", "odd"},
		"decomp.tsv.gz": {"# cp\tstored", "00C0\t0041 0300", "10000\t!EINVAL"},
		"ccc.tsv.gz":    {"high\t0301", "low\t0300", "nz\t0301\t3", "pair\t0301\t0300\t=", "unknown"},
		"seq.tsv.gz":    {"0041 0300\t0041 0300", "0041\t!ENAMETOOLONG"},
		"fold.tsv.gz":   fold,
		"ign.tsv.gz":    fold,
		"order.tsv.gz":  order,
		"hfsx.tsv.gz":   order,
		"present.tsv":   {"0000\tE29080\tlookup=ok", "0041\t41", "D800\t!EILSEQ"},
		"lookup.tsv.gz": {"FFFE\tab=1\t0041=0"},
		"probe.tsv.gz":  {"FFFE\t0061\t0041< 0042="},
		"facts.tsv":     {"kct\tHFS+\tCF"},
	}
}

func writeFiles(t *testing.T, files map[string][]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, lines := range files {
		if lines == nil {
			continue
		}
		if err := writeLines(filepath.Join(dir, name), lines); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestLoadMeasured(t *testing.T) {
	m, err := loadMeasured(writeFiles(t, testFiles()))
	if err != nil {
		t.Fatal(err)
	}
	if m.meta["date"] != "2026-09-28" || len(m.meta) != 1 {
		t.Errorf("meta = %v", m.meta)
	}
	if !slices.Equal(m.decomp[0xC0], []uint16{0x41, 0x300}) || m.derr[0x10000] != "!EINVAL" {
		t.Errorf("decomp = %v, derr = %v", m.decomp, m.derr)
	}
	if m.probeHi != 0x301 || m.probeLo != 0x300 || m.nz[0x301] != "3" || len(m.pairs) != 1 || m.pairs[0] != (cccPair{0x301, 0x300, '='}) {
		t.Errorf("ccc: %04X %04X %v %v", m.probeHi, m.probeLo, m.nz, m.pairs)
	}
	if len(m.seq) != 2 || m.seq[0].in != "A\u0300" || !slices.Equal(m.seq[0].out, []uint16{0x41, 0x300}) || m.seq[1].err != "!ENAMETOOLONG" {
		t.Errorf("seq = %+v", m.seq)
	}
	for _, f := range []foldFile{m.fold, m.ign} {
		if f.kct != 0xCF || f.pre != "a" || f.post != "b" || len(f.entries) != 5 {
			t.Fatalf("fold = %+v", f)
		}
		if e := f.entries[2]; !slices.Equal(e.mid, []uint16{'C'}) || e.input != "C" {
			t.Errorf("range entry = %+v", e)
		}
		if e := f.entries[3]; !slices.Equal(e.mid, []uint16{'d'}) || e.input != "D" || !slices.Equal(e.colliders, []string{"d", "D"}) {
			t.Errorf("entry = %+v", e)
		}
		if e := f.entries[4]; len(e.mid) != 0 || e.input != "" || !slices.Equal(e.colliders, []string{"\u200c"}) {
			t.Errorf("ignorable entry = %+v", e)
		}
	}
	for _, f := range []orderFile{m.order, m.hfsx} {
		if f.kct != 0xBC || len(f.entries) != 2 || !slices.Equal(f.entries[1].colliders, []string{"a"}) {
			t.Errorf("order = %+v", f)
		}
	}
	if len(m.present) != 3 || string(m.present[0].name) != "\u2400" || !m.present[0].lookup || m.present[1].lookup || m.present[2].err != "!EILSEQ" {
		t.Errorf("present = %+v", m.present)
	}
	if len(m.lookup) != 1 || m.lookup[0].u != 0xFFFE || m.lookup[0].probes[0] != (lookupProbe{"ab", true}) || m.lookup[0].probes[1].found {
		t.Errorf("lookup = %+v", m.lookup)
	}
	if len(m.probe) != 1 || m.probe[0].prefix != 'a' || m.probe[0].rels[1] != (probeRel{'B', '='}) {
		t.Errorf("probe = %+v", m.probe)
	}
	if len(m.facts) != 1 {
		t.Errorf("facts = %v", m.facts)
	}
}

func TestLoadMeasuredErrors(t *testing.T) {
	for _, c := range []struct {
		file  string
		lines []string // nil: file missing
	}{
		{"meta.tsv", nil},
		{"decomp.tsv.gz", nil},
		{"decomp.tsv.gz", []string{"ZZ\t0041"}},
		{"decomp.tsv.gz", []string{"0041"}},
		{"decomp.tsv.gz", []string{"0041\tZZ"}},
		{"ccc.tsv.gz", nil},
		{"seq.tsv.gz", nil},
		{"seq.tsv.gz", []string{"ZZ\t0041"}},
		{"seq.tsv.gz", []string{"0041\tZZ"}},
		{"fold.tsv.gz", nil},
		{"fold.tsv.gz", []string{"#pre ZZ"}},
		{"fold.tsv.gz", []string{"#post ZZ"}},
		{"fold.tsv.gz", []string{"ZZ\t0041"}},
		{"fold.tsv.gz", []string{"0041\tZZ"}},
		{"fold.tsv.gz", []string{"0041\t0041\tZZ"}},
		{"ign.tsv.gz", nil},
		{"order.tsv.gz", nil},
		{"order.tsv.gz", []string{"ZZ\t0041"}},
		{"order.tsv.gz", []string{"0041\tZZ"}},
		{"order.tsv.gz", []string{"0041\t0041\tZZ"}},
		{"hfsx.tsv.gz", nil},
		{"present.tsv", nil},
		{"present.tsv", []string{"ZZ\t41"}},
		{"lookup.tsv.gz", nil},
		{"probe.tsv.gz", nil},
		{"facts.tsv", nil},
	} {
		files := testFiles()
		files[c.file] = c.lines
		if _, err := loadMeasured(writeFiles(t, files)); err == nil {
			t.Errorf("%s %q: loadMeasured succeeded", c.file, c.lines)
		}
	}
}
