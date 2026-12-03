package hfsplus

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"testing"
)

// treeAttrKey is an attributes key of an ASCII name.
func treeAttrKey(cnid, start uint32, name string) []byte {
	k := treeCat(treeBE16(12+2*len(name)), make([]byte, 2), treeBE32(cnid), treeBE32(start), treeBE16(len(name)))
	for i := range len(name) {
		k = append(k, treeBE16(int(name[i]))...)
	}
	return k
}

func treeAttrInline(value string) []byte {
	return treeCat(treeBE32(attrInline), make([]byte, 8), treeBE32(uint32(len(value))), []byte(value))
}

func treeExtentRec(e ...Extent) []byte {
	b := make([]byte, 64)
	for i, x := range e {
		binary.BigEndian.PutUint32(b[8*i:], x.StartBlock)
		binary.BigEndian.PutUint32(b[8*i+4:], x.BlockCount)
	}
	return b
}

func treeAttrFork(size uint64, total uint32, e ...Extent) []byte {
	return treeCat(treeBE32(attrFork), make([]byte, 4), binary.BigEndian.AppendUint64(nil, size), make([]byte, 4), treeBE32(total), treeExtentRec(e...))
}

func treeAttrExtents(e ...Extent) []byte {
	return treeCat(treeBE32(attrExtents), make([]byte, 4), treeExtentRec(e...))
}

// treeEightBlocks is eight one-block extents, of blocks 2 to 9.
var treeEightBlocks = []Extent{{2, 1}, {3, 1}, {4, 1}, {5, 1}, {6, 1}, {7, 1}, {8, 1}, {9, 1}}

// newTreeAttributes makes an attributes B-tree of nodes 1 on, node 1 its root and only searched
// leaf, on a volume with blocks 2 to 11 filled with their block number.
func newTreeAttributes(t *testing.T, nodes ...[]byte) *treeVol {
	t.Helper()
	tv := newTreeVol(12)
	for blk := 2; blk < 12; blk++ {
		tv.put(blk, bytes.Repeat([]byte{byte(blk)}, treeNodeSize))
	}
	bt, err := tv.tree(treeAttributes, "attributes B-tree", 0, append([][]byte{treeHeader(1, 1, 1, 1, uint32(len(nodes)+1)).node()}, nodes...)...)
	if err != nil {
		t.Fatal(err)
	}
	tv.attributes = bt
	return tv
}

func TestTreeAttributes(t *testing.T) {
	ctx := context.Background()
	tv := newTreeAttributes(t, treeLeaf(0, 0,
		treeCat(treeAttrKey(20, 0, "big"), treeAttrFork(10*treeNodeSize, 10, treeEightBlocks...)),
		treeCat(treeAttrKey(20, 8, "big"), treeAttrExtents(Extent{10, 2})),
		treeCat(treeAttrKey(20, 0, "small"), treeAttrInline("hello")),
		treeCat(treeAttrKey(21, 0, "a"), make([]byte, 2)),
		treeCat(treeAttrKey(22, 0, "a"), treeBE32(attrInline), make([]byte, 6)),
		treeCat(treeAttrKey(23, 0, "a"), treeBE32(attrInline), make([]byte, 8), treeBE32(100), []byte("abcd")),
		treeCat(treeAttrKey(24, 0, "a"), treeBE32(attrFork), make([]byte, 46)),
		treeCat(treeAttrKey(25, 0, "a"), treeBE32(0x99), make([]byte, 20)),
		treeCat(treeAttrKey(26, 0, "lost"), treeAttrFork(10*treeNodeSize, 10, treeEightBlocks...)),
		treeCat(treeAttrKey(27, 0, "notext"), treeAttrFork(10*treeNodeSize, 10, treeEightBlocks...)),
		treeCat(treeAttrKey(27, 8, "notext"), treeAttrInline("not extents")),
		treeCat(treeAttrKey(28, 0, "huge"), treeAttrFork(200000, 49)),
		treeCat(treeAttrKey(29, 0, "badfork"), treeAttrFork(100, 0)),
		treeCat(treeAttrKey(30, 0, "short"), treeAttrFork(1000, 1)),
	))

	as, err := tv.attrs(ctx, 20)
	if err != nil || len(as) != 2 || as[0].name != "big" || as[0].size() != 10*treeNodeSize || as[1].name != "small" || as[1].size() != 5 {
		t.Fatalf("attrs 20: %v, %v", as, err)
	}
	if b, err := tv.readAttr(ctx, 20, as[1], maxXattrSize); err != nil || string(b) != "hello" {
		t.Errorf("small: %q, %v", b, err)
	}
	// The fork's last two blocks are in the extents record that starts at its block 8.
	var want []byte
	for _, blk := range []byte{2, 3, 4, 5, 6, 7, 8, 9, 10, 11} {
		want = append(want, bytes.Repeat([]byte{blk}, treeNodeSize)...)
	}
	if b, err := tv.readAttr(ctx, 20, as[0], maxXattrSize); err != nil || !bytes.Equal(b, want) {
		t.Errorf("big: %d bytes, %v", len(b), err)
	}
	if as, err := tv.attrs(ctx, 30); len(as) != 1 || err != nil {
		t.Errorf("attrs of the last CNID: %v, %v", as, err)
	}
	if a, err := tv.attr(ctx, 20, "none"); a != nil || err != nil {
		t.Errorf("attr none: %v, %v", a, err)
	}
	for _, name := range []string{"", "\xff", strings.Repeat("x", maxAttrNameLen+1)} {
		if _, err := tv.attr(ctx, 20, name); !errors.Is(err, errInvalidName) {
			t.Errorf("attr %q: %v", name, err)
		}
	}

	for cnid := uint32(21); cnid <= 25; cnid++ {
		_, err := tv.attr(ctx, cnid, "a")
		treeWantCorrupt(t, "attr", err)
		_, err = tv.attrs(ctx, cnid)
		treeWantCorrupt(t, "attrs", err)
	}
	for cnid, name := range map[uint32]string{26: "lost", 27: "notext", 28: "huge", 29: "badfork", 30: "short"} {
		a, err := tv.attr(ctx, cnid, name)
		if err != nil || a == nil {
			t.Errorf("attr %s: %v, %v", name, a, err)
			continue
		}
		_, err = tv.readAttr(ctx, cnid, a, maxXattrSize)
		treeWantCorrupt(t, "readAttr "+name, err)
	}

	// A volume without an attributes file has no attributes.
	tv.attributes = nil
	if as, err := tv.attrs(ctx, 20); as != nil || err != nil {
		t.Errorf("no attributes file: attrs %v, %v", as, err)
	}
	if a, err := tv.attr(ctx, 20, "small"); a != nil || err != nil {
		t.Errorf("no attributes file: attr %v, %v", a, err)
	}
}

func TestTreeAttributesBadKeys(t *testing.T) {
	ctx := context.Background()
	// Leaf 2 is out of order, then has a key too short to decode.
	tv := newTreeAttributes(t,
		treeLeaf(2, 0, treeCat(treeAttrKey(50, 0, "a"), treeAttrInline("1"))),
		treeLeaf(0, 1,
			treeCat(treeAttrKey(49, 0, "z"), treeAttrInline("2")),
			treeCat(treeAttrKey(50, 0, "b"), treeAttrInline("3")),
			treeCat(treeBE16(4), treeBE32(50), treeAttrInline("4"))))
	_, err := tv.attrs(ctx, 50)
	treeWantCorrupt(t, "attrs over a 4-byte key", err)
	tv = newTreeAttributes(t, treeLeaf(0, 0, treeCat(treeBE16(4), treeBE32(50), treeAttrInline("4"))))
	_, err = tv.attrs(ctx, 50)
	treeWantCorrupt(t, "attrs searching a 4-byte key", err)

	// Looking up the extents of a fork attribute meets a key whose name is too long.
	tv = newTreeAttributes(t, treeLeaf(0, 0,
		treeCat(treeAttrKey(40, 0, "big"), treeAttrFork(10*treeNodeSize, 10, treeEightBlocks...)),
		treeCat(treeAttrKey(40, 4, "big"), treeAttrExtents(Extent{10, 2})),
		treeCat(treeBE16(12), make([]byte, 2), treeBE32(40), treeBE32(8), treeBE16(200), treeAttrInline(""))))
	a, err := tv.attr(ctx, 40, "big")
	if err != nil || a == nil {
		t.Fatalf("attr big: %v, %v", a, err)
	}
	_, err = tv.readAttr(ctx, 40, a, maxXattrSize)
	treeWantCorrupt(t, "readAttr over a key of 200 units", err)
}

func TestTreeBytesReaderAt(t *testing.T) {
	r := bytesReaderAt("hello")
	p := make([]byte, 3)
	if n, err := r.ReadAt(p, 1); n != 3 || err != nil || string(p) != "ell" {
		t.Errorf("ReadAt(1) = %d %q, %v", n, p, err)
	}
	if n, err := r.ReadAt(p, 3); n != 2 || err != io.EOF || string(p[:n]) != "lo" {
		t.Errorf("ReadAt(3) = %d %q, %v", n, p[:n], err)
	}
	if n, err := r.ReadAt(p, 5); n != 0 || err != io.EOF {
		t.Errorf("ReadAt(5) = %d, %v", n, err)
	}
	if _, err := r.ReadAt(p, -1); !errors.Is(err, errInvalidOffset) {
		t.Errorf("ReadAt(-1): %v", err)
	}
}
