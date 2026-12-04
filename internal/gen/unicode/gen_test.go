package main

import (
	"slices"
	"strings"
	"testing"
)

func newMeasured() *measured {
	return &measured{meta: map[string]string{}, decomp: map[rune][]uint16{}, derr: map[rune]string{}, nz: map[uint16]string{}}
}

func newTables() *tables { return &tables{decomp: map[uint16][]uint16{}} }

// wantFails checks that rep failed with every one of want (substrings).
func wantFails(t *testing.T, rep *report, want ...string) {
	t.Helper()
	all := strings.Join(rep.fails, "\n")
	for _, w := range want {
		if !strings.Contains(all, w) {
			t.Errorf("no failure %q in:\n%s", w, all)
		}
	}
}

func TestReportFailCap(t *testing.T) {
	rep := &report{}
	for i := 0; i < 60; i++ {
		rep.failf("f%d", i)
	}
	if len(rep.fails) != 51 || rep.fails[49] != "f49" || rep.fails[50] != "..." {
		t.Errorf("fails = %d, last %q", len(rep.fails), rep.fails[len(rep.fails)-1])
	}
}

func TestCandStored(t *testing.T) {
	// A decomposition whose marks are out of canonical order.
	u := &ucd{chars: map[rune]*ucdChar{
		0xE000: {Decomp: []rune{'A', 0x301, 0x316}},
		0x301:  {CCC: 230},
		0x316:  {CCC: 220},
	}}
	if got := candStored(u, 0xE000); !slices.Equal(got, []uint16{'A', 0x316, 0x301}) {
		t.Errorf("candStored = %s", fmtUnits(got))
	}
}

func TestTestedCodePoints(t *testing.T) {
	m := newMeasured()
	m.decomp[0x10400] = []uint16{0xD801, 0xDC00}
	m.derr[0x10000] = "!EINVAL"
	m.derr['A'] = "!EINVAL"
	got := testedCodePoints(m)
	if n := 0xFFFF - 1 - 0x800; len(got) != n+2 || got[n] != 0x10000 || got[n+1] != 0x10400 {
		t.Errorf("%d code points, tail %X", len(got), got[len(got)-2:])
	}
}

func TestBuildDecompFailures(t *testing.T) {
	u := testUCD(t)
	m := newMeasured()
	m.derr['A'] = "!EINVAL"
	m.decomp[':'] = []uint16{':'}
	m.decomp[0x2400] = []uint16{0x2400}
	rep := &report{}
	// Every other code point stored as itself: Unicode 3.2 disagrees on the
	// decomposable ones, and Hangul syllables are not decomposed.
	buildDecomp(u, m, newTables(), rep)
	wantFails(t, rep, "U+0041 could not be created", "':' stored as 003A", "U+2400 stored as 2400", "Hangul U+AC00 stored as AC00")
	if !slices.ContainsFunc(rep.lines, func(l string) bool {
		return strings.Contains(l, "difference: U+00C0 kernel 00C0, Unicode 3.2 0041 0300")
	}) {
		t.Errorf("U+00C0 difference not reported:\n%s", strings.Join(rep.lines, "\n"))
	}
}

func TestBuildCCC(t *testing.T) {
	u := testUCD(t) // classes: U+0300-0305 230, U+0316 220
	m := newMeasured()
	m.pairs = []cccPair{
		{0x316, 0x300, '>'},                      // representatives against Unicode's order
		{0x301, 0x300, '='}, {0x301, 0x316, '='}, // equal to two classes
		{0x302, 0x316, '>'},                      // Unicode's 230 fits above 220
		{0x303, 0x300, '>'},                      // above 230: 231
		{0x304, 0x300, '>'}, {0x304, 0x316, '<'}, // no room
		{0x305, 0x300, '?'},
	}
	for _, v := range []uint16{0x300, 0x301, 0x302, 0x303, 0x304, 0x305} {
		m.nz[v] = "x"
	}
	tb := newTables()
	rep := &report{}
	buildCCC(u, m, tb, rep)
	wantFails(t, rep,
		"kernel orders reps U+0316 > U+0300",
		"U+0301 equal to reps of classes 230 and 220",
		"class 230 for U+0301 contradicts U+0316 =",
		"no class for U+0304 between 230 and 220",
		"inconsistent reordering of U+0305 and U+0300")
	if tb.ccc[0x300] != 230 || tb.ccc[0x302] != 230 || tb.ccc[0x303] != 231 {
		t.Errorf("classes %d %d %d", tb.ccc[0x300], tb.ccc[0x302], tb.ccc[0x303])
	}
	all := strings.Join(rep.lines, "\n")
	if !strings.Contains(all, "combining class: U+0303 kernel 231, Unicode 3.2 230") || !strings.Contains(all, "U+0316(220)") {
		t.Errorf("report:\n%s", all)
	}
}

func TestVerifyConversionFailures(t *testing.T) {
	m := newMeasured()
	for r := rune(sBase); r < sBase+sCount; r++ {
		m.decomp[r] = hangul(r)
	}
	m.seq = []seqCase{
		{in: "", out: []uint16{'A'}},
		{in: "A", err: "!EILSEQ"},
		{in: "/", err: "!EILSEQ"},
		{in: "/", err: "!ENAMETOOLONG"},
	}
	m.facts = [][]string{
		{"kct", "HFS+", "CF"},
		{"create", "invalid_slash", "!EINVAL"},
		{"create", "colon", "!ENAMETOOLONG"},
		{"create", "mystery", "stored 0041"},
	}
	rep := &report{}
	verifyConversion(m, newTables(), rep)
	wantFails(t, rep,
		"decomp: toHFS(003A) = 002F, kernel stored 003A",
		"seq: toHFS(-): invalid name, kernel stored 0041",
		"seq: 0041 kernel !EILSEQ",
		"seq: 002F kernel !EILSEQ",
		"fact colon: kernel ENAMETOOLONG, model accepts",
		"fact mystery: toHFS(-): invalid name")
	if len(rep.fails) != 7 {
		t.Errorf("%d failures:\n%s", len(rep.fails), strings.Join(rep.fails, "\n"))
	}
}

func TestFactInput(t *testing.T) {
	for _, l := range []string{"colon", "u2400", "ascii255", "ascii256", "e_acute127", "e_acute128", "hangul85", "hangul86",
		"supp127", "supp128", "ascii254_zwnj", "ascii255_zwnj", "percent"} {
		if factInput(l) == "" {
			t.Errorf("factInput(%q) is empty", l)
		}
	}
	if factInput("mystery") != "" {
		t.Error("factInput of an unknown label")
	}
}

func TestBuildFoldFailures(t *testing.T) {
	u := testUCD(t)
	m := newMeasured()
	m.fold = foldFile{entries: []foldEntry{
		{colliders: []string{"\u200c", "ab", "/"}}, // ignorables, two of them bad
		{mid: []uint16{'A'}, colliders: []string{"a", "\u212a", "xy"}},
		{mid: []uint16{0x212B}}, // ANGSTROM SIGN: its lowercase U+00E5 is not stored
		{mid: []uint16{'0'}},
	}}
	m.ign = foldFile{entries: []foldEntry{{colliders: []string{"\u200d"}}}}
	m.lookup = []lookupCase{
		{u: 'A'},
		{u: 0xFFFE, probes: []lookupProbe{{"ab", true}}},
		{u: 0xFFFD, probes: []lookupProbe{{"ab", false}, {"0041", true}}},
		{u: 0xC0},
		{u: 0xC1},
	}
	m.probe = []probeCase{
		{u: 0xC0, prefix: 'a', rels: []probeRel{{0xE0, '='}}}, // only the lowercase fits
		{u: 0xC1, prefix: 'a', rels: []probeRel{{'0', '>'}}},  // nothing fits
	}
	tb := newTables()
	rep := &report{}
	buildFold(u, m, tb, rep)
	wantFails(t, rep,
		"fold: multi-unit ignorable 0061 0062",
		"fold: toHFS(002F): invalid name",
		"fold: multi-unit ignorable -",
		"fold: U+0041 collided with multi-unit 0078 0079",
		"fold: U+200D ignorable only in a+c+b",
		"fold: no value for class [8491] between 0061 and 0030",
		"fold: lookup case U+0041 is storable",
		"fold: neither U+00C1 nor its lowercase fits the leaf probes")
	for _, c := range []struct{ u, f uint16 }{{'A', 'a'}, {0x212A, 'a'}, {0x200C, 0}, {0xFFFE, 0}, {0xFFFD, 'a'}, {0xC0, 0xE0}, {0x212B, 0x212B}} {
		if tb.fold[c.u] != c.f {
			t.Errorf("fold[%04X] = %04X, want %04X", c.u, tb.fold[c.u], c.f)
		}
	}

	m.fold.entries = []foldEntry{
		{colliders: []string{"\u200c"}},
		{mid: []uint16{'a'}},
		{mid: []uint16{0x212B}}, // takes U+00E5 by order
		{mid: []uint16{0x1000}},
	}
	m.ign.entries = []foldEntry{{colliders: []string{"\u200c", "\u200d"}}}
	m.lookup = []lookupCase{{u: 0xE5}}
	m.probe = nil
	rep = &report{}
	buildFold(u, m, newTables(), rep)
	wantFails(t, rep,
		"fold: ignorables differ between x+c (1) and a+c+b (2)",
		"fold: U+00E5 would fold to 00E5, a measured class value")
	if !slices.ContainsFunc(rep.lines, func(l string) bool { return strings.Contains(l, "{212B} -> 00E5") }) {
		t.Errorf("report:\n%s", strings.Join(rep.lines, "\n"))
	}
}

func TestVerifyFoldFailures(t *testing.T) {
	m := newMeasured()
	m.fold = foldFile{pre: "a", post: "b", entries: []foldEntry{
		{mid: []uint16{'B'}},
		{mid: []uint16{'A'}, colliders: []string{"C"}},
	}}
	m.ign = foldFile{kct: 0xCF}
	m.order = orderFile{entries: []orderEntryM{
		{stored: []uint16{'B'}},
		{stored: []uint16{'A'}, colliders: []string{"C"}},
	}}
	m.hfsx = orderFile{kct: 0xBC}
	m.lookup = []lookupCase{{u: 'A', probes: []lookupProbe{{"ab", true}, {"0041", true}}}}
	m.probe = []probeCase{{u: 'A', prefix: 'a', rels: []probeRel{{'B', '<'}, {'A', '='}}}}
	tb := newTables()
	for i := range tb.fold {
		tb.fold[i] = uint16(i)
	}
	rep := &report{}
	verifyFold(m, tb, rep)
	wantFails(t, rep,
		"fold: key compare type 00",
		"fold order: 0061 0042 0062 then 0061 0041 0062 on disk, compare says 1",
		"fold collision: 0061 0043 0062 collided with 0061 0041 0062",
		"order: key compare type 00, want CF",
		"order (CF): 0042 then 0041 on disk",
		"collision (CF): 0043 collided with 0041",
		"lookup: stored 0061 0041 0062, lookup 0061 0062 found=true",
		"probe: kernel 0061 0042 < 0061 0041, compare says 1")
	if len(rep.fails) != 8 {
		t.Errorf("%d failures:\n%s", len(rep.fails), strings.Join(rep.fails, "\n"))
	}
}

func TestCompareBinary(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{{"a", "b", -1}, {"b", "a", 1}, {"a", "ab", -1}, {"ab", "a", 1}, {"ab", "ab", 0}, {"", "", 0}} {
		if got := compareBinary(utf16Of(c.a), utf16Of(c.b)); got != c.want {
			t.Errorf("compareBinary(%q, %q) = %d", c.a, c.b, got)
		}
	}
}

func TestWrap(t *testing.T) {
	long := strings.Repeat("x", 100)
	if got := wrap(long+" y", 92); !slices.Equal(got, []string{long + " y"}) { // no space to break at
		t.Errorf("wrap = %q", got)
	}
	if got := wrap("one two three", 8); !slices.Equal(got, []string{"one two", "  three"}) {
		t.Errorf("wrap = %q", got)
	}
}
