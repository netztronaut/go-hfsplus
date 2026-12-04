package hfsplus

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"testing"
)

// treeDecmpfs is a com.apple.decmpfs attribute held inline: the header, then data.
func treeDecmpfs(typ uint32, size uint64, data []byte) *attribute {
	b := binary.LittleEndian.AppendUint32(nil, decmpfsMagic)
	b = binary.LittleEndian.AppendUint32(b, typ)
	b = binary.LittleEndian.AppendUint64(b, size)
	return &attribute{name: XattrDecmpfs, inline: append(b, data...)}
}

func treeZlib(s string) []byte {
	var b bytes.Buffer
	w := zlib.NewWriter(&b)
	w.Write([]byte(s))
	w.Close()
	return b.Bytes()
}

func treeLE32(v ...uint32) []byte {
	var b []byte
	for _, x := range v {
		b = binary.LittleEndian.AppendUint32(b, x)
	}
	return b
}

// treeRsrcVol is a volume whose blocks from 2 on hold rsrc, the resource fork of the record it
// returns.
func treeRsrcVol(rsrc []byte) (*treeVol, *Record) {
	blocks := (len(rsrc) + treeNodeSize - 1) / treeNodeSize
	tv := newTreeVol(2 + blocks)
	copy(tv.img[2*treeNodeSize:], rsrc)
	return tv, &Record{CNID: 20, ResourceFork: treeFork(2, uint32(blocks), uint64(len(rsrc)))}
}

func TestTreeDecmpfsInline(t *testing.T) {
	ctx := context.Background()
	tv := newTreeVol(1)
	rec := &Record{CNID: 20}
	open := func(a *attribute) (*decmpfsFile, error) { return tv.openDecmpfs(ctx, rec, a) }

	d, err := open(treeDecmpfs(1, 5, []byte("hello")))
	if err != nil {
		t.Fatal(err)
	}
	p := make([]byte, 8)
	if n, err := d.ReadAt(p, 1); n != 4 || err != io.EOF || string(p[:n]) != "ello" {
		t.Errorf("type 1 ReadAt(1) = %d %q, %v", n, p[:n], err)
	}
	if _, err := d.ReadAt(p, -1); !errors.Is(err, errInvalidOffset) {
		t.Errorf("ReadAt(-1): %v", err)
	}
	if n, err := d.ReadAt(p, 5); n != 0 || err != io.EOF {
		t.Errorf("ReadAt(5) = %d, %v", n, err)
	}
	d, err = open(treeDecmpfs(3, 0, nil))
	if err != nil {
		t.Fatal(err)
	}
	if n, err := d.ReadAt(p, 0); n != 0 || err != io.EOF {
		t.Errorf("empty file: %d, %v", n, err)
	}
	d, err = open(treeDecmpfs(3, 11, treeZlib("hello world")))
	if err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(io.NewSectionReader(d, 0, d.size)); err != nil || string(b) != "hello world" {
		t.Errorf("type 3: %q, %v", b, err)
	}

	d, err = open(treeDecmpfs(11, 5, []byte("\xFFhello")))
	if err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(io.NewSectionReader(d, 0, d.size)); err != nil || string(b) != "hello" {
		t.Errorf("type 11 stored: %q, %v", b, err)
	}

	for what, a := range map[string]*attribute{
		"attribute past its limit":  {name: XattrDecmpfs, fork: &ForkData{LogicalSize: maxDecmpfsAttr + 1}},
		"8-byte attribute":          {name: XattrDecmpfs, inline: make([]byte, 8)},
		"bad magic":                 {name: XattrDecmpfs, inline: make([]byte, 16)},
		"size of 2^63":              treeDecmpfs(1, 1<<63, nil),
		"no data":                   treeDecmpfs(3, 10, nil),
		"type 1 short":              treeDecmpfs(1, 10, []byte("hello")),
		"not zlib":                  treeDecmpfs(3, 10, []byte{0, 0}),
		"zlib stream short":         treeDecmpfs(3, 10, treeZlib("abc")),
		"stored chunk short":        treeDecmpfs(3, 10, []byte{0xFF, 'a'}),
		"type 7 stored chunk short": treeDecmpfs(7, 10, []byte{0x06, 'a'}),
		"not LZVN":                  treeDecmpfs(7, 10, []byte{0x01, 0x02}),
		"not LZFSE":                 treeDecmpfs(11, 10, []byte("bvx?")),
	} {
		_, err := open(a)
		treeWantCorrupt(t, what, err)
	}
	for what, a := range map[string]*attribute{
		"type 99":                  treeDecmpfs(99, 10, []byte{1}),
		"attribute-held of 64 MiB": treeDecmpfs(1, maxInlineSize+1, []byte{1}),
	} {
		if _, err := open(a); !errors.Is(err, ErrUnsupported) {
			t.Errorf("%s: %v", what, err)
		}
	}

	// No caller hands decode an empty chunk, but it refuses one rather than index it.
	d = &decmpfsFile{hdr: DecmpfsHeader{Type: 3}}
	treeWantCorrupt(t, "empty chunk", d.decode(make([]byte, 1), nil))
}

func TestTreeDecmpfsResourceFork(t *testing.T) {
	ctx := context.Background()
	// Type 8: nchunks+1 offsets, then LZVN chunks, each here stored, behind its 0x06 marker.
	const size = decmpfsChunkSize + 4464
	want := make([]byte, size)
	for i := range want {
		want[i] = byte(i * 7)
	}
	tab := treeLE32(12, 12+1+decmpfsChunkSize, 12+1+decmpfsChunkSize+1+4464)
	rsrc := treeCat(tab, []byte{0x06}, want[:decmpfsChunkSize], []byte{0x06}, want[decmpfsChunkSize:])
	tv, rec := treeRsrcVol(rsrc)
	d, err := tv.openDecmpfs(ctx, rec, treeDecmpfs(8, size, nil))
	if err != nil {
		t.Fatal(err)
	}
	p := make([]byte, 4000)
	if n, err := d.ReadAt(p, decmpfsChunkSize-2000); n != 4000 || err != nil || !bytes.Equal(p, want[decmpfsChunkSize-2000:][:4000]) {
		t.Errorf("across chunks: %d, %v", n, err)
	}
	if n, err := d.ReadAt(p, size-100); n != 100 || err != io.EOF || !bytes.Equal(p[:n], want[size-100:]) {
		t.Errorf("past the end: %d, %v", n, err)
	}

	// Type 4: a resource fork whose header gives the data offset, then the resource's length, the
	// chunk count and (offset, size) pairs relative to the count.
	type4 := func(count uint32, chunk []byte) []byte {
		b := treeCat(treeBE32(16), make([]byte, 12), treeBE32(0), treeLE32(count))
		if chunk != nil {
			b = treeCat(b, treeLE32(12, uint32(len(chunk))), chunk)
		}
		return b
	}
	tv, rec = treeRsrcVol(type4(1, append([]byte{0xFF}, "hello"...)))
	d, err = tv.openDecmpfs(ctx, rec, treeDecmpfs(4, 5, nil))
	if err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(io.NewSectionReader(d, 0, 5)); err != nil || string(b) != "hello" {
		t.Errorf("type 4: %q, %v", b, err)
	}

	for what, c := range map[string]struct {
		typ  uint32
		rsrc []byte
	}{
		"type 4 fork of 8 bytes":        {4, make([]byte, 8)},
		"type 4 data past the fork":     {4, treeCat(treeBE32(100), make([]byte, 12))},
		"type 4 of 2 chunks":            {4, type4(2, nil)},
		"type 4 table past the fork":    {4, type4(1, nil)},
		"type 8 fork of 2 bytes":        {8, []byte{8, 0}},
		"type 8 table of 99 bytes":      {8, treeLE32(99, 100)},
		"type 8 table past the fork":    {8, treeLE32(8)},
		"type 8 empty chunk":            {8, treeLE32(8, 8)},
		"type 8 chunk ends before":      {8, treeLE32(8, 4)},
		"type 8 stored chunk too short": {8, treeCat(treeLE32(8, 9), []byte{0x06})},
	} {
		tv, rec := treeRsrcVol(c.rsrc)
		d, err := tv.openDecmpfs(ctx, rec, treeDecmpfs(c.typ, 10, nil))
		if err == nil {
			_, err = d.ReadAt(p, 0)
		}
		treeWantCorrupt(t, what, err)
	}

	// A resource fork larger than its blocks.
	tv, rec = treeRsrcVol(tab)
	rec.ResourceFork.LogicalSize = 2 * treeNodeSize
	_, err = tv.openDecmpfs(ctx, rec, treeDecmpfs(8, size, nil))
	treeWantCorrupt(t, "resource fork past its blocks", err)

	// A chunk that reaches a block the device does not have.
	tv, rec = treeRsrcVol(treeLE32(8, treeNodeSize+11))
	tv.totalBlocks++
	rec.ResourceFork = treeFork(2, 2, 2*treeNodeSize)
	d, err = tv.openDecmpfs(ctx, rec, treeDecmpfs(8, 10, nil))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.ReadAt(p, 0); !errors.Is(err, ErrCorrupt) {
		t.Errorf("chunk past the device: %v", err)
	}
}
