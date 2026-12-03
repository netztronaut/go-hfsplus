package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf16"
)

var be = binary.BigEndian

// bareFixture writes the Apple_HFS partition of the APM fixture image
// testdata/images/<name>.img.gz to a file: the bare (layout NONE) image
// readCatalog expects.
func bareFixture(t *testing.T, name string) string {
	t.Helper()
	f, err := os.Open(filepath.Join("../../../testdata/images", name+".img.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	img, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	for blk := 1; blk*512+512 <= len(img); blk++ {
		e := img[blk*512:]
		if string(e[:2]) != "PM" {
			break
		}
		if strings.HasPrefix(string(e[48:80]), "Apple_HFS") { // or Apple_HFSX
			start, n := int(be.Uint32(e[8:]))*512, int(be.Uint32(e[12:]))*512
			p := filepath.Join(t.TempDir(), name+".hfs")
			if err := os.WriteFile(p, img[start:start+n], 0o644); err != nil {
				t.Fatal(err)
			}
			return p
		}
	}
	t.Fatalf("%s: no Apple_HFS partition", name)
	return ""
}

// goldenRoot returns name -> CNID of the root's entries in a fixture's golden listing.
func goldenRoot(t *testing.T, name string) map[string]uint32 {
	t.Helper()
	f, err := os.Open(filepath.Join("../../../testdata/images", name+".golden"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	out := map[string]uint32{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fl := strings.Split(sc.Text(), "\t")
		if len(fl) < 7 || fl[0] == "." || strings.Contains(fl[0], "/") {
			continue
		}
		id, err := strconv.ParseUint(fl[6], 10, 32)
		if err != nil {
			t.Fatal(err)
		}
		out[fl[0]] = uint32(id)
	}
	return out
}

func TestReadCatalogFixtures(t *testing.T) {
	for _, c := range []struct {
		name, sig string
		kct       uint8
	}{{"hfsplus-apm", "H+", 0xCF}, {"hfsx-apm", "HX", 0xBC}} {
		t.Run(c.name, func(t *testing.T) {
			p := bareFixture(t, c.name)
			cat, err := readCatalog(p)
			if err != nil {
				t.Fatal(err)
			}
			if cat.Signature != c.sig || cat.KeyCompareType != c.kct || cat.NodeSize == 0 {
				t.Errorf("catalog %s, kct %02X, node size %d", cat.Signature, cat.KeyCompareType, cat.NodeSize)
			}
			img, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]uint32{}
			var prev []uint16
			for i, r := range cat.children(2) {
				// The name offsets point at the names in the image.
				for j, u := range r.Name {
					if x := be.Uint16(img[r.NameOff+int64(2*j):]); x != u {
						t.Fatalf("%q: unit %d at offset %d is %04X", string(utf16.Decode(r.Name)), j, r.NameOff, x)
					}
				}
				if r.Index >= r.NodeRecs || r.Node == 0 {
					t.Errorf("%q: record %d of %d in node %d", string(utf16.Decode(r.Name)), r.Index, r.NodeRecs, r.Node)
				}
				// HFSX keys are in binary order.
				if c.kct == 0xBC && i > 0 && compareBinary(prev, r.Name) >= 0 {
					t.Errorf("children out of order: %q then %q", string(utf16.Decode(prev)), string(utf16.Decode(r.Name)))
				}
				prev = r.Name
				got[string(utf16.Decode(r.Name))] = r.CNID
			}
			want := goldenRoot(t, c.name)
			if len(want) == 0 {
				t.Fatal("empty golden root")
			}
			for n, id := range want {
				if got[n] != id {
					t.Errorf("root entry %q: CNID %d, golden %d", n, got[n], id)
				}
			}
		})
	}
}

// A synthetic bare image with 512-byte blocks and nodes: volume header in
// block 2, extents B-tree in blocks 4-5, catalog B-tree in blocks 8-9 and,
// through the extents overflow file, block 12.
const synBS = 512

type synImage []byte

func catRec(parent uint32, name string, typ int16, cnid uint32) []byte {
	u := utf16.Encode([]rune(name))
	b := make([]byte, 8+2*len(u)+12)
	be.PutUint16(b, uint16(6+2*len(u)))
	be.PutUint32(b[2:], parent)
	be.PutUint16(b[6:], uint16(len(u)))
	for i, x := range u {
		be.PutUint16(b[8+2*i:], x)
	}
	r := b[8+2*len(u):]
	be.PutUint16(r, uint16(typ))
	be.PutUint32(r[8:], cnid)
	return b
}

func putExtents(b []byte, ext []extent) {
	for i, e := range ext {
		be.PutUint32(b[8*i:], e.start)
		be.PutUint32(b[8*i+4:], e.count)
	}
}

func extRec(forkType byte, fileID uint32, ext ...extent) []byte {
	b := make([]byte, 12+64)
	be.PutUint16(b, 10)
	b[2] = forkType
	be.PutUint32(b[4:], fileID)
	putExtents(b[12:], ext)
	return b
}

func (im synImage) node(blk int, kind int8, flink uint32, recs ...[]byte) {
	nd := im[blk*synBS : (blk+1)*synBS]
	be.PutUint32(nd, flink)
	nd[8] = byte(kind)
	be.PutUint16(nd[10:], uint16(len(recs)))
	off := 14
	for i, r := range recs {
		be.PutUint16(nd[synBS-2*(i+1):], uint16(off))
		off += copy(nd[off:], r)
	}
}

func (im synImage) header(blk int, firstLeaf uint32, kct uint8) {
	h := make([]byte, 106)
	be.PutUint32(h[10:], firstLeaf)
	be.PutUint16(h[18:], synBS)
	h[37] = kct
	im.node(blk, 1, 0, h)
}

func (im synImage) volumeHeader(sig string, extExt []extent, catBlocks uint32, catExt []extent) {
	vh := im[1024:1536]
	clear(vh)
	copy(vh, sig)
	be.PutUint32(vh[40:], synBS)
	putExtents(vh[0xC0+16:], extExt)
	be.PutUint32(vh[0x110+12:], catBlocks)
	putExtents(vh[0x110+16:], catExt)
}

func newSynImage() synImage {
	im := make(synImage, 16*synBS)
	im.volumeHeader("H+", []extent{{4, 2}}, 3, []extent{{8, 2}})
	im.header(4, 1, 0)
	im.node(5, -1, 0,
		extRec(0, 4, extent{12, 1}),
		extRec(1, 4, extent{13, 1}), // resource fork
		extRec(0, 5, extent{14, 1})) // another file
	im.header(8, 1, 0xCF)
	im.node(9, -1, 2,
		catRec(1, "Vol", 1, 2),
		catRec(2, "a", 2, 16),
		catRec(2, "b\u00e9", 1, 17))
	im.node(12, -1, 0,
		catRec(2, "", 3, 0), // thread record under the root
		catRec(17, "c", 2, 18))
	return im
}

func (im synImage) write(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "syn.hfs")
	if err := os.WriteFile(p, im, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReadCatalogSynthetic(t *testing.T) {
	cat, err := readCatalog(newSynImage().write(t))
	if err != nil {
		t.Fatal(err)
	}
	if cat.Signature != "H+" || cat.KeyCompareType != 0xCF || cat.NodeSize != synBS || len(cat.Records) != 5 {
		t.Fatalf("catalog %+v", cat)
	}
	want := []catRecord{
		{2, utf16.Encode([]rune("a")), 2, 16, 9*synBS + 14 + catRecLen("Vol") + 8, 1, 1, 3},
		{2, utf16.Encode([]rune("b\u00e9")), 1, 17, 9*synBS + 14 + catRecLen("Vol") + catRecLen("a") + 8, 1, 2, 3},
	}
	got := cat.children(2)
	if len(got) != len(want) {
		t.Fatalf("children(2) = %+v", got)
	}
	for i := range want {
		if !slices.Equal(got[i].Name, want[i].Name) || got[i].ParentID != want[i].ParentID || got[i].Type != want[i].Type ||
			got[i].CNID != want[i].CNID || got[i].NameOff != want[i].NameOff || got[i].Node != want[i].Node ||
			got[i].Index != want[i].Index || got[i].NodeRecs != want[i].NodeRecs {
			t.Errorf("children(2)[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
	if r := cat.Records[4]; r.Node != 2 || r.Index != 1 || r.NodeRecs != 2 || r.ParentID != 17 || r.NameOff != 12*synBS+14+catRecLen("")+8 {
		t.Errorf("overflow record %+v", r)
	}
}

func catRecLen(name string) int64 { return int64(len(catRec(0, name, 0, 0))) }

func TestReadCatalogErrors(t *testing.T) {
	for _, c := range []struct {
		name string
		edit func(im synImage) synImage
		want string
	}{
		{"short", func(im synImage) synImage { return im[:1200] }, "EOF"},
		{"signature", func(im synImage) synImage { copy(im[1024:], "BD"); return im }, "no HFS+ volume header"},
		{"extents tree", func(im synImage) synImage {
			im.volumeHeader("H+", nil, 3, []extent{{8, 2}})
			return im
		}, "extents overflow"},
		{"catalog header", func(im synImage) synImage {
			im.volumeHeader("HX", []extent{{4, 2}}, 0, nil)
			return im
		}, "beyond fork extents"},
		{"index node", func(im synImage) synImage { im[9*synBS+8] = 0; return im }, "not a leaf"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := readCatalog(c.edit(newSynImage()).write(t))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("readCatalog = %v, want error containing %q", err, c.want)
			}
		})
	}
	if _, err := readCatalog(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("readCatalog of a missing file succeeded")
	}
}

func TestLeafRecords(t *testing.T) {
	im := newSynImage()
	r := bytes.NewReader(im)
	cat := &forkMap{synBS, []extent{{8, 2}, {12, 1}}}
	n := 0
	if _, err := leafRecords(r, cat, func(nd []byte, off int64, rec int) error { n++; return nil }); err != nil || n != 5 {
		t.Errorf("leafRecords: %d records, %v", n, err)
	}
	stop := errors.New("stop")
	if _, err := leafRecords(r, cat, func([]byte, int64, int) error { return stop }); err != stop {
		t.Errorf("leafRecords = %v, want the callback's error", err)
	}
	// The first leaf links to itself.
	loop := slices.Clone(im)
	be.PutUint32(loop[9*synBS:], 1)
	if _, err := leafRecords(bytes.NewReader(loop), cat, func([]byte, int64, int) error { return nil }); err == nil || !strings.Contains(err.Error(), "leaf loop") {
		t.Errorf("leafRecords on a loop = %v", err)
	}
	// The second leaf lies beyond the fork.
	if _, err := leafRecords(r, &forkMap{synBS, []extent{{8, 2}}}, func([]byte, int64, int) error { return nil }); err == nil {
		t.Error("leafRecords past the fork succeeded")
	}
	// The header cannot be read.
	if _, err := readHeader(bytes.NewReader(im[:100]), cat); err == nil {
		t.Error("readHeader of a short image succeeded")
	}
}

func TestReadNode(t *testing.T) {
	img := make([]byte, 8*256)
	for i := range img {
		img[i] = byte(i / 256)
	}
	r := bytes.NewReader(img)
	// Node 0 in two 256-byte blocks of different extents.
	f := &forkMap{256, []extent{{1, 1}, {5, 1}}}
	nd, base, err := readNode(r, f, 0, 512)
	if err != nil || base != 256 || nd[0] != 1 || nd[255] != 1 || nd[256] != 5 || nd[511] != 5 {
		t.Errorf("readNode across extents: base %d, %v", base, err)
	}
	// A node smaller than a block: node 0 is the first half of block 1.
	nd, base, err = readNode(r, &forkMap{1024, []extent{{1, 1}}}, 0, 512)
	if err != nil || base != 1024 || len(nd) != 512 || nd[0] != 4 || nd[511] != 5 {
		t.Errorf("readNode within a block: base %d, %v", base, err)
	}
	for _, c := range []struct {
		name string
		r    io.ReaderAt
		f    *forkMap
		n    uint32
	}{
		{"beyond", r, f, 1},
		{"half beyond", r, &forkMap{256, []extent{{1, 1}}}, 0},
		{"short image", bytes.NewReader(img[:300]), f, 0},
	} {
		if _, _, err := readNode(c.r, c.f, c.n, 512); err == nil {
			t.Errorf("readNode %s succeeded", c.name)
		}
	}
}

func TestParseExtents(t *testing.T) {
	b := make([]byte, 64)
	putExtents(b, []extent{{3, 1}, {0, 0}, {9, 2}})
	if got := parseExtents(b); !slices.Equal(got, []extent{{3, 1}, {9, 2}}) {
		t.Errorf("parseExtents = %v", got)
	}
}
