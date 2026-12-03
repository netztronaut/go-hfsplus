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

// The cov_tree tests lay out B-trees node by node on a small in-memory volume, so that each check
// the reader makes of a node, a key or a record can be given the one inconsistency it guards
// against.

const treeNodeSize = 4096

// treeVol is a volume over an in-memory partition of treeNodeSize-byte allocation blocks, on
// which a test lays out B-tree nodes and fork data and opens trees.
type treeVol struct {
	*volume
	img []byte
}

func newTreeVol(blocks int) *treeVol {
	img := make([]byte, blocks*treeNodeSize)
	v := &volume{
		dev:         &device{r: bytes.NewReader(img), size: int64(len(img))},
		size:        int64(len(img)),
		blockSize:   treeNodeSize,
		totalBlocks: uint32(blocks),
		cache:       newNodeCache(1 << 20),
		decompressors: map[uint32]Decompressor{
			3: decompressZlib, 4: decompressZlib,
			7: decompressLZVN, 8: decompressLZVN,
			11: decompressLZFSE, 12: decompressLZFSE,
		},
	}
	return &treeVol{volume: v, img: img}
}

// put writes b from block blk on.
func (tv *treeVol) put(blk int, b ...[]byte) {
	for i, x := range b {
		copy(tv.img[(blk+i)*treeNodeSize:], x)
	}
}

// pub returns the volume as the package's callers see it.
func (tv *treeVol) pub() *Volume { return &Volume{volume: tv.volume, ctx: context.Background()} }

// treeFork is the fork data of n blocks from blk, size bytes long.
func treeFork(blk, n uint32, size uint64) ForkData {
	return ForkData{LogicalSize: size, TotalBlocks: n, Extents: [8]Extent{{StartBlock: blk, BlockCount: n}}}
}

// tree writes nodes from block blk on and opens them as a B-tree.
func (tv *treeVol) tree(id int, name string, blk int, nodes ...[]byte) (*btree, error) {
	tv.put(blk, nodes...)
	f, err := tv.newFork(name, treeFork(uint32(blk), uint32(len(nodes)), uint64(len(nodes)*treeNodeSize)), nil)
	if err != nil {
		return nil, err
	}
	return tv.openBTree(context.Background(), id, name, f)
}

func treeBE16(v int) []byte    { return binary.BigEndian.AppendUint16(nil, uint16(v)) }
func treeBE32(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }

func treeCat(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

// treeNode lays out a node holding recs.
func treeNode(kind int8, height uint8, fLink, bLink uint32, recs ...[]byte) []byte {
	b := make([]byte, treeNodeSize)
	binary.BigEndian.PutUint32(b[0:], fLink)
	binary.BigEndian.PutUint32(b[4:], bLink)
	b[8] = byte(kind)
	b[9] = height
	binary.BigEndian.PutUint16(b[10:], uint16(len(recs)))
	off := nodeDescriptorSize
	for i, r := range recs {
		binary.BigEndian.PutUint16(b[treeNodeSize-2*(i+1):], uint16(off))
		off += copy(b[off:], r)
	}
	binary.BigEndian.PutUint16(b[treeNodeSize-2*(len(recs)+1):], uint16(off))
	return b
}

func treeLeaf(fLink, bLink uint32, recs ...[]byte) []byte {
	return treeNode(kindLeaf, 1, fLink, bLink, recs...)
}

// treeHdr is a header record, which node lays out as a header node.
type treeHdr struct {
	depth                    int
	root, first, last, total uint32
	nodeSize, maxKeyLen      int
	attrs                    uint32
	compare                  uint8
}

// treeHeader is the header of a tree of total nodes with variable-length index keys.
func treeHeader(depth int, root, first, last, total uint32) treeHdr {
	return treeHdr{depth: depth, root: root, first: first, last: last, total: total,
		nodeSize: treeNodeSize, maxKeyLen: 516, attrs: btBigKeys | btVariableIndexKeys}
}

func (h treeHdr) node() []byte {
	rec := make([]byte, 106)
	binary.BigEndian.PutUint16(rec[0:], uint16(h.depth))
	binary.BigEndian.PutUint32(rec[2:], h.root)
	binary.BigEndian.PutUint32(rec[10:], h.first)
	binary.BigEndian.PutUint32(rec[14:], h.last)
	binary.BigEndian.PutUint16(rec[18:], uint16(h.nodeSize))
	binary.BigEndian.PutUint16(rec[20:], uint16(h.maxKeyLen))
	binary.BigEndian.PutUint32(rec[22:], h.total)
	rec[37] = h.compare
	binary.BigEndian.PutUint32(rec[38:], h.attrs)
	return treeNode(kindHeader, 0, 0, 0, rec, make([]byte, 128), make([]byte, treeNodeSize-nodeDescriptorSize-106-128-8))
}

// treeNumKey is a record of the B-tree tests' own: a key of one big-endian number, then data.
func treeNumKey(k uint32, data ...byte) []byte {
	return treeCat(treeBE16(4), treeBE32(k), data)
}

// treeNumSearch searches records made by treeNumKey.
func treeNumSearch(want uint32) keyCompare {
	return func(key []byte) (int, error) {
		if len(key) != 4 {
			return 0, errBadKey
		}
		k := binary.BigEndian.Uint32(key)
		switch {
		case k < want:
			return -1, nil
		case k > want:
			return 1, nil
		}
		return 0, nil
	}
}

func treeWantCorrupt(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, ErrCorrupt) {
		t.Errorf("%s: %v, want ErrCorrupt", what, err)
	}
}

func TestTreeOpenBTree(t *testing.T) {
	tv := newTreeVol(8)
	if _, err := tv.tree(0, "test B-tree", 0, treeHeader(1, 1, 1, 1, 2).node(), treeLeaf(0, 0)); err != nil {
		t.Fatalf("a valid header: %v", err)
	}

	// A fork too short for the header record.
	f, err := tv.newFork("short", treeFork(0, 1, 64), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tv.openBTree(context.Background(), 0, "test B-tree", f); !errors.Is(err, ErrCorrupt) {
		t.Errorf("64-byte fork: %v", err)
	}

	notHeader := treeHeader(1, 1, 1, 1, 2).node()
	notHeader[8] = byte(kindMap)
	if _, err := tv.tree(0, "test B-tree", 0, notHeader, treeLeaf(0, 0)); !errors.Is(err, ErrCorrupt) {
		t.Errorf("node 0 of kind map: %v", err)
	}

	for what, mod := range map[string]func(*treeHdr){
		"node size 256":         func(h *treeHdr) { h.nodeSize = 256 },
		"node size 3000":        func(h *treeHdr) { h.nodeSize = 3000 },
		"node size 65535":       func(h *treeHdr) { h.nodeSize = 65535 },
		"more nodes than fork":  func(h *treeHdr) { h.total = 3 },
		"depth 17":              func(h *treeHdr) { h.depth = 17 },
		"root 0":                func(h *treeHdr) { h.root = 0 },
		"root past the nodes":   func(h *treeHdr) { h.root = 2 },
		"no big keys":           func(h *treeHdr) { h.attrs = btVariableIndexKeys },
		"maximum key length 4":  func(h *treeHdr) { h.maxKeyLen = 4 },
		"maximum key length 3k": func(h *treeHdr) { h.maxKeyLen = 3000 },
	} {
		h := treeHeader(1, 1, 1, 1, 2)
		mod(&h)
		if _, err := tv.tree(0, "test B-tree", 0, h.node(), treeLeaf(0, 0)); !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: %v", what, err)
		}
	}
}

// treeFailReader fails every read that reaches from.
type treeFailReader struct {
	r    io.ReaderAt
	from int64
}

// treeDiskError is the error treeFailReader fails with.
type treeDiskError struct{}

func (treeDiskError) Error() string { return "disk error" }

func (f treeFailReader) ReadAt(p []byte, off int64) (int, error) {
	if off+int64(len(p)) > f.from {
		return 0, treeDiskError{}
	}
	return f.r.ReadAt(p, off)
}

func TestTreeNode(t *testing.T) {
	ctx := context.Background()
	badOffset := treeLeaf(0, 0, treeNumKey(1))
	binary.BigEndian.PutUint16(badOffset[treeNodeSize-2:], 10)
	tooMany := treeLeaf(0, 0)
	binary.BigEndian.PutUint16(tooMany[10:], 3000)
	nodes := [][]byte{
		treeHeader(1, 1, 1, 1, 9).node(),
		treeLeaf(0, 0, treeNumKey(1)),
		treeNode(kindMap, 0, 0, 0, []byte{0xFF}),
		treeNode(kindLeaf, 2, 0, 0),
		treeNode(kindIndex, 1, 0, 0),
		treeNode(7, 0, 0, 0),
		badOffset,
		tooMany,
		treeLeaf(0, 0), // read from beyond the device
	}
	tv := newTreeVol(len(nodes) - 1)
	tv.totalBlocks = uint32(len(nodes))
	bt, err := tv.tree(0, "test B-tree", 0, nodes...)
	if err != nil {
		t.Fatal(err)
	}
	for num, ok := range []bool{true, true, true, false, false, false, false, false, false} {
		n, err := bt.node(ctx, uint32(num))
		if ok != (err == nil) {
			t.Errorf("node %d: %v", num, err)
			continue
		}
		if ok && int(n.kind) != int(int8(nodes[num][8])) {
			t.Errorf("node %d: kind %d", num, n.kind)
		}
		if !ok && !errors.Is(err, ErrCorrupt) {
			t.Errorf("node %d: %v, want ErrCorrupt", num, err)
		}
	}
	a, _ := bt.node(ctx, 1)
	if b, _ := bt.node(ctx, 1); a != b {
		t.Errorf("node 1 was not cached")
	}
	treeWantCorrupt(t, "node past the tree", func() error { _, err := bt.node(ctx, 9); return err }())

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := bt.node(canceled, 1); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled context: %v", err)
	}

	// A read the disk fails is a corrupt node, its cause in the message.
	tv.cache = newNodeCache(-1)
	tv.dev.r = treeFailReader{r: bytes.NewReader(tv.img), from: 2 * treeNodeSize}
	if _, err := bt.node(ctx, 1); err != nil {
		t.Errorf("node 1 before the failure: %v", err)
	}
	if _, err := bt.node(ctx, 2); !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), treeDiskError{}.Error()) {
		t.Errorf("failing read: %v", err)
	}
}

func TestTreeKey(t *testing.T) {
	leaf := treeLeaf(0, 0,
		treeNumKey(1, 'a', 'b'),
		[]byte{0},                         // no room for the key length
		treeCat(treeBE16(600)),            // longer than the maximum
		treeCat(treeBE16(8), treeBE32(3)), // longer than the record
	)
	// An index node of a tree with fixed-size index keys: each key takes maxKeyLen bytes.
	fixed := func(k uint32, child ...byte) []byte {
		r := treeCat(treeBE16(4), treeBE32(k), make([]byte, 6))
		return append(r, child...)
	}
	index := treeNode(kindIndex, 2, 0, 0, fixed(1, 0, 0, 0, 1), fixed(2, 0, 0), treeCat(treeBE16(600)))
	h := treeHeader(2, 2, 1, 1, 3)
	h.attrs, h.maxKeyLen = btBigKeys, 10
	tv := newTreeVol(3)
	bt, err := tv.tree(0, "test B-tree", 0, h.node(), leaf, index)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := bt.node(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	k, d, err := bt.key(ln, 0)
	if err != nil || binary.BigEndian.Uint32(k) != 1 || string(d) != "ab" {
		t.Errorf("record 0: key %x data %q, %v", k, d, err)
	}
	for i := 1; i < 4; i++ {
		_, _, err := bt.key(ln, i)
		treeWantCorrupt(t, "leaf record", err)
	}

	in, err := bt.node(context.Background(), 2)
	if err != nil {
		t.Fatal(err)
	}
	if c, err := bt.child(in, 0); err != nil || c != 1 {
		t.Errorf("child 0 = %d, %v", c, err)
	}
	_, err = bt.child(in, 1)
	treeWantCorrupt(t, "child pointer of 2 bytes", err)
	_, err = bt.child(in, 2)
	treeWantCorrupt(t, "child of a bad key", err)
}

func TestTreeSearch(t *testing.T) {
	ctx := context.Background()
	search := func(t *testing.T, depth int, cmp keyCompare, nodes ...[]byte) error {
		t.Helper()
		tv := newTreeVol(len(nodes) + 1)
		bt, err := tv.tree(0, "test B-tree", 0, append([][]byte{treeHeader(depth, 1, 2, 2, uint32(len(nodes)+1)).node()}, nodes...)...)
		if err != nil {
			t.Fatal(err)
		}
		_, _, _, err = bt.search(ctx, cmp)
		return err
	}
	root := func(recs ...[]byte) []byte { return treeNode(kindIndex, 2, 0, 0, recs...) }
	idx := func(k, child uint32) []byte { return treeNumKey(k, treeBE32(child)...) }

	// A two-level tree finds its records, and a key before them all in the first leaf.
	tv := newTreeVol(4)
	bt, err := tv.tree(0, "test B-tree", 0,
		treeHeader(2, 1, 2, 3, 4).node(),
		root(idx(10, 2), idx(20, 3)),
		treeLeaf(3, 0, treeNumKey(10), treeNumKey(15)),
		treeLeaf(0, 2, treeNumKey(20), treeNumKey(25)))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		key       uint32
		leaf      uint32
		i         int
		wantExact bool
	}{{5, 2, -1, false}, {15, 2, 1, true}, {22, 3, 0, false}, {25, 3, 1, true}} {
		n, i, exact, err := bt.search(ctx, treeNumSearch(c.key))
		if err != nil || n.num != c.leaf || i != c.i || exact != c.wantExact {
			t.Errorf("search %d: node %v record %d exact %v, %v", c.key, n, i, exact, err)
		}
	}

	for what, err := range map[string]error{
		"child past the tree":  search(t, 2, treeNumSearch(1), root(idx(1, 9)), treeLeaf(0, 0)),
		"map node at height 1": search(t, 2, treeNumSearch(1), root(idx(1, 2)), treeNode(kindMap, 1, 0, 0, []byte{0})),
		"empty root":           search(t, 1, treeNumSearch(1), treeLeaf(0, 0)),
		"bad key":              search(t, 1, treeNumSearch(1), treeLeaf(0, 0, []byte{0})),
		"undecodable key":      search(t, 1, treeNumSearch(1), treeLeaf(0, 0, treeCat(treeBE16(2), []byte{0, 0}))),
		"no child pointer":     search(t, 2, treeNumSearch(1), root(treeNumKey(1)), treeLeaf(0, 0)),
	} {
		treeWantCorrupt(t, what, err)
	}
	// A node of the wrong height for its level.
	treeWantCorrupt(t, "index node of height 3 at height 2", search(t, 2, treeNumSearch(1), treeNode(kindIndex, 3, 0, 0, idx(1, 2))))

	// An empty tree has nothing to find.
	tv = newTreeVol(1)
	bt, err = tv.tree(0, "test B-tree", 0, treeHeader(0, 0, 0, 0, 1).node())
	if err != nil {
		t.Fatal(err)
	}
	if n, i, _, err := bt.search(ctx, treeNumSearch(1)); n != nil || i != -1 || err != nil {
		t.Errorf("empty tree: %v %d %v", n, i, err)
	}
}

func TestTreeWalk(t *testing.T) {
	ctx := context.Background()
	// walk reads every record from the first leaf of a tree whose leaves are nodes 1 on.
	walk := func(t *testing.T, nodes ...[]byte) (int, error) {
		t.Helper()
		tv := newTreeVol(len(nodes) + 1)
		bt, err := tv.tree(0, "test B-tree", 0, append([][]byte{treeHeader(1, 1, 1, 1, uint32(len(nodes)+1)).node()}, nodes...)...)
		if err != nil {
			t.Fatal(err)
		}
		n, err := bt.node(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		w := bt.walkFrom(n, -1)
		for i := 0; ; i++ {
			_, _, ok, err := w.next(ctx)
			if err != nil || !ok {
				return i, err
			}
		}
	}
	if n, err := walk(t, treeLeaf(2, 0, treeNumKey(1)), treeLeaf(0, 1, treeNumKey(2), treeNumKey(3))); n != 3 || err != nil {
		t.Errorf("two leaves: %d records, %v", n, err)
	}
	for what, nodes := range map[string][][]byte{
		"bad key":          {treeLeaf(0, 0, treeNumKey(1), []byte{0})},
		"fLink past tree":  {treeLeaf(5, 0, treeNumKey(1))},
		"loop":             {treeLeaf(2, 0, treeNumKey(1)), treeLeaf(1, 1, treeNumKey(2))},
		"bad next node":    {treeLeaf(2, 0, treeNumKey(1)), treeNode(9, 0, 0, 1)},
		"index in chain":   {treeLeaf(2, 0, treeNumKey(1)), treeNode(kindIndex, 2, 0, 1, treeNumKey(2))},
		"bLink mismatched": {treeLeaf(2, 0, treeNumKey(1)), treeLeaf(0, 7, treeNumKey(2))},
	} {
		_, err := walk(t, nodes...)
		treeWantCorrupt(t, what, err)
	}
}

func TestTreeNodeCache(t *testing.T) {
	c := newNodeCache(3 * treeNodeSize)
	a, b := &node{num: 1}, &node{num: 1}
	c.put(0, 1, a, treeNodeSize)
	c.put(0, 1, b, treeNodeSize) // a second reader of the same node keeps the first copy
	if got := c.get(0, 1); got != a {
		t.Errorf("cached %p, want the first %p", got, a)
	}
	if c.used != treeNodeSize {
		t.Errorf("%d bytes in use after putting one node twice", c.used)
	}
	for num := uint32(2); num < 6; num++ {
		c.put(0, num, &node{num: num}, treeNodeSize)
	}
	if c.get(0, 1) != nil || c.get(0, 2) != nil || c.get(0, 5) == nil {
		t.Errorf("not the least recently used evicted")
	}
	c.put(0, 9, &node{}, 4*treeNodeSize) // larger than the cache
	if c.get(0, 9) != nil {
		t.Errorf("a node larger than the cache was cached")
	}
	off := newNodeCache(-1)
	off.put(0, 1, a, 1)
	if off.get(0, 1) != nil {
		t.Errorf("a disabled cache cached")
	}
}
