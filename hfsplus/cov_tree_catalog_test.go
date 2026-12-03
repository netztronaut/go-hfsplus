package hfsplus

import (
	"context"
	"errors"
	"io/fs"
	"testing"
)

// treeCatKey is a catalog key of an ASCII name.
func treeCatKey(parent uint32, name string) []byte {
	k := treeCat(treeBE16(6+2*len(name)), treeBE32(parent), treeBE16(len(name)))
	for i := range len(name) {
		k = append(k, treeBE16(int(name[i]))...)
	}
	return k
}

// treeFolderRec and treeFileRec are folder and file records of cnid, empty but for their type.
func treeFolderRec(cnid uint32) []byte {
	return treeCat(treeBE16(recFolder), make([]byte, 6), treeBE32(cnid), make([]byte, folderRecordSize-12))
}

func treeFileRec(cnid uint32) []byte {
	return treeCat(treeBE16(recFile), make([]byte, 6), treeBE32(cnid), make([]byte, fileRecordSize-12))
}

// treeThreadRec is a thread record naming parent and name.
func treeThreadRec(typ int, parent uint32, name string) []byte {
	return treeCat(treeBE16(typ), make([]byte, 2), treeCatKey(parent, name)[2:])
}

// newTreeCatalog makes a catalog of nodes 1 on, node 1 its root and only searched leaf.
func newTreeCatalog(t *testing.T, nodes ...[]byte) *treeVol {
	t.Helper()
	tv := newTreeVol(len(nodes) + 1)
	bt, err := tv.tree(treeCatalog, "catalog B-tree", 0, append([][]byte{treeHeader(1, 1, 1, 1, uint32(len(nodes)+1)).node()}, nodes...)...)
	if err != nil {
		t.Fatal(err)
	}
	tv.catalog = bt
	return tv
}

// treeCatalogOf makes a catalog of one leaf holding recs.
func treeCatalogOf(t *testing.T, recs ...[]byte) *treeVol {
	t.Helper()
	return newTreeCatalog(t, treeLeaf(0, 0, recs...))
}

func TestTreeCatalog(t *testing.T) {
	ctx := context.Background()
	tv := treeCatalogOf(t,
		treeCat(treeCatKey(2, ""), treeThreadRec(recFolderThread, 1, "root")),
		treeCat(treeCatKey(2, "a"), treeFolderRec(20)),
		treeCat(treeCatKey(2, "bad"), treeBE16(recFolder), make([]byte, 8)),
		treeCat(treeCatKey(2, "file"), treeFileRec(21)),
		treeCat(treeCatKey(2, "thr"), treeThreadRec(recFileThread, 2, "thr")),
		treeCat(treeCatKey(20, ""), treeThreadRec(recFolderThread, 2, "a")),
		treeCat(treeCatKey(20, "deep"), treeFileRec(22)),
		treeCat(treeCatKey(21, ""), treeThreadRec(recFileThread, 2, "file")),
		treeCat(treeCatKey(22, ""), treeThreadRec(recFileThread, 20, "deep")),
		treeCat(treeCatKey(30, ""), treeBE16(recFileThread), make([]byte, 4)),                // too short
		treeCat(treeCatKey(31, ""), treeFolderRec(31)),                                       // not a thread
		treeCat(treeCatKey(32, ""), treeBE16(recFileThread), make([]byte, 6), treeBE16(300)), // name too long
		treeCat(treeCatKey(33, ""), treeThreadRec(recFileThread, 2, "missing")),
		treeCat(treeCatKey(34, ""), treeThreadRec(recFolderThread, 2, "a")), // CNID 20's name
		treeCat(treeCatKey(35, ""), treeThreadRec(recFolderThread, 2, "bad")),
		treeCat(treeCatKey(36, ""), treeThreadRec(recFolderThread, 37, "x")), // 36 and 37 are each other's parent
		treeCat(treeCatKey(37, ""), treeThreadRec(recFolderThread, 36, "y")),
		treeCat(treeCatKey(38, ""), treeThreadRec(recFolderThread, 1, "z")), // a second root
	)

	r, err := tv.lookup(ctx, 2, utf16Of("A"))
	if err != nil || r == nil || r.CNID != 20 || r.Name != "a" || r.ParentID != 2 || !r.IsFolder {
		t.Errorf("lookup a: %+v, %v", r, err)
	}
	if names, err := treeList(t, tv, 20); len(names) != 1 || names[0] != "deep" || err != nil {
		t.Errorf("list 20: %q, %v", names, err)
	}
	tv.caseSensitive = true
	if r, err := tv.lookup(ctx, 2, utf16Of("A")); r != nil || err != nil {
		t.Errorf("case-sensitive lookup A: %+v, %v", r, err)
	}
	tv.caseSensitive = false
	if r, err := tv.lookup(ctx, 2, utf16Of("none")); r != nil || err != nil {
		t.Errorf("lookup none: %+v, %v", r, err)
	}
	for _, name := range []string{"bad", "thr"} {
		_, err := tv.lookup(ctx, 2, utf16Of(name))
		treeWantCorrupt(t, "lookup "+name, err)
	}

	if parent, name, folder, err := tv.thread(ctx, 21); err != nil || parent != 2 || nameFromHFS(name) != "file" || folder {
		t.Errorf("thread 21: %d %q %v %v", parent, nameFromHFS(name), folder, err)
	}
	if _, _, _, err := tv.thread(ctx, 99); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("thread 99: %v", err)
	}
	for _, cnid := range []uint32{30, 31, 32} {
		_, _, _, err := tv.thread(ctx, cnid)
		treeWantCorrupt(t, "thread", err)
	}

	if r, err := tv.byID(ctx, 22); err != nil || r.CNID != 22 || r.Name != "deep" {
		t.Errorf("byID 22: %+v, %v", r, err)
	}
	if _, err := tv.byID(ctx, 99); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("byID 99: %v", err)
	}
	for _, cnid := range []uint32{33, 34, 35} {
		_, err := tv.byID(ctx, cnid)
		treeWantCorrupt(t, "byID", err)
	}

	v := tv.pub()
	for cnid, want := range map[uint32]string{2: ".", 20: "a", 22: "a/deep"} {
		if p, err := v.PathOf(cnid); err != nil || p != want {
			t.Errorf("PathOf(%d) = %q, %v, want %q", cnid, p, err, want)
		}
	}
	if _, err := v.PathOf(99); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("PathOf(99): %v", err)
	}
	for _, cnid := range []uint32{30, 36, 38} {
		_, err := v.PathOf(cnid)
		treeWantCorrupt(t, "PathOf", err)
	}
}

func TestTreeCatalogBadKeys(t *testing.T) {
	ctx := context.Background()
	for what, rec := range map[string][]byte{
		"key of 4 bytes":        treeCat(treeBE16(4), treeBE32(2)),
		"name of 300 units":     treeCat(treeBE16(8), treeBE32(2), treeBE16(300)),
		"name past the key end": treeCat(treeBE16(8), treeBE32(2), treeBE16(2)),
	} {
		tv := treeCatalogOf(t, treeCat(rec, treeFolderRec(20)))
		_, err := tv.lookup(ctx, 2, utf16Of("a"))
		treeWantCorrupt(t, what+": lookup", err)
		_, err = tv.byID(ctx, 20)
		treeWantCorrupt(t, what+": byID", err)
		_, err = tv.pub().PathOf(20)
		treeWantCorrupt(t, what+": PathOf", err)
		_, err = tv.list(ctx, 2)
		treeWantCorrupt(t, what+": list", err)
	}
}

// treeList lists the folder parent, returning the names before the end or the first error.
func treeList(t *testing.T, tv *treeVol, parent uint32) ([]string, error) {
	t.Helper()
	ctx := context.Background()
	it, err := tv.list(ctx, parent)
	if err != nil {
		t.Fatalf("list %d: %v", parent, err)
	}
	var names []string
	for {
		r, err := it.next(ctx)
		if err != nil || r == nil {
			return names, err
		}
		names = append(names, r.Name)
	}
}

func TestTreeCatalogList(t *testing.T) {
	// Leaf 2 is out of order and holds a thread record under a name, which the listing skips,
	// and a short folder record, which ends it.
	tv := newTreeCatalog(t,
		treeLeaf(2, 0,
			treeCat(treeCatKey(2, ""), treeThreadRec(recFolderThread, 1, "root")),
			treeCat(treeCatKey(2, "a"), treeFolderRec(20))),
		treeLeaf(0, 1,
			treeCat(treeCatKey(1, "zz"), treeFolderRec(19)),
			treeCat(treeCatKey(2, "b"), treeFolderRec(21)),
			treeCat(treeCatKey(2, "c"), treeThreadRec(recFolderThread, 2, "c")),
			treeCat(treeCatKey(2, "d"), treeBE16(recFolder), make([]byte, 8))))
	names, err := treeList(t, tv, 2)
	if len(names) != 2 || names[0] != "a" || names[1] != "b" {
		t.Errorf("listed %q", names)
	}
	treeWantCorrupt(t, "short folder record", err)

	// The last folder of the catalog ends at the end of the leaf chain.
	if names, err := treeList(t, tv, 21); len(names) != 0 || err != nil {
		t.Errorf("empty folder at the end: %q, %v", names, err)
	}

	// A bad key, and a bad leaf link, end the listing with an error.
	tv = treeCatalogOf(t,
		treeCat(treeCatKey(2, ""), treeThreadRec(recFolderThread, 1, "root")),
		treeCat(treeCatKey(2, "a"), treeFolderRec(20)),
		treeCat(treeBE16(4), treeBE32(2), treeFolderRec(21)))
	names, err = treeList(t, tv, 2)
	if len(names) != 1 {
		t.Errorf("listed %q before the bad key", names)
	}
	treeWantCorrupt(t, "bad key", err)
	tv = newTreeCatalog(t, treeLeaf(7, 0,
		treeCat(treeCatKey(2, ""), treeThreadRec(recFolderThread, 1, "root")),
		treeCat(treeCatKey(2, "a"), treeFolderRec(20))))
	_, err = treeList(t, tv, 2)
	treeWantCorrupt(t, "fLink past the tree", err)

	// An empty catalog lists nothing.
	tv = newTreeVol(1)
	bt, err := tv.tree(treeCatalog, "catalog B-tree", 0, treeHeader(0, 0, 0, 0, 1).node())
	if err != nil {
		t.Fatal(err)
	}
	tv.catalog = bt
	if names, err := treeList(t, tv, 2); len(names) != 0 || err != nil {
		t.Errorf("empty catalog: %q, %v", names, err)
	}
}

// treeExtKey is an extents overflow key.
func treeExtKey(forkType uint8, cnid, start uint32) []byte {
	return treeCat(treeBE16(10), []byte{forkType, 0}, treeBE32(cnid), treeBE32(start))
}

func TestTreeOverflow(t *testing.T) {
	ctx := context.Background()
	ext := make([]byte, 64)
	copy(ext, treeCat(treeBE32(100), treeBE32(2)))
	tv := newTreeVol(2)
	bt, err := tv.tree(treeExtents, "extents overflow B-tree", 0, treeHeader(1, 1, 1, 1, 2).node(), treeLeaf(0, 0,
		treeCat(treeExtKey(forkData, 20, 8), ext),
		treeCat(treeExtKey(forkData, 21, 8), make([]byte, 10))))
	if err != nil {
		t.Fatal(err)
	}
	tv.extents = bt
	if e, err := tv.overflow(20, forkData)(ctx, 8); err != nil || e == nil || e[0] != (Extent{100, 2}) {
		t.Errorf("data fork of 20 from block 8: %v, %v", e, err)
	}
	if e, err := tv.overflow(20, forkResource)(ctx, 8); err != nil || e != nil {
		t.Errorf("resource fork of 20 from block 8: %v, %v", e, err)
	}
	_, err = tv.overflow(21, forkData)(ctx, 8)
	treeWantCorrupt(t, "10-byte extent record", err)

	tv = newTreeVol(2)
	if tv.extents, err = tv.tree(treeExtents, "extents overflow B-tree", 0, treeHeader(1, 1, 1, 1, 2).node(),
		treeLeaf(0, 0, treeCat(treeBE16(4), treeBE32(20), ext))); err != nil {
		t.Fatal(err)
	}
	_, err = tv.overflow(20, forkData)(ctx, 8)
	treeWantCorrupt(t, "4-byte extents key", err)
}
