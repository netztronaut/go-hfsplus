package hfsplus

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strings"
	"sync/atomic"
	"testing"
)

// apiPart returns a private copy of the HFS+ partition of a fixture image, to corrupt.
func apiPart(t testing.TB, name string) []byte {
	t.Helper()
	disk := loadImage(t, name)
	off, size := partitionOf(t, disk)
	return bytes.Clone(disk[off : off+size])
}

func apiOpen(t testing.TB, part []byte, opts Options) *Volume {
	t.Helper()
	v, err := Open(bytes.NewReader(part), int64(len(part)), opts)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// apiFind returns the offsets in part of the record data following every copy of key whose
// record check accepts: B-tree nodes keep stale copies of records they no longer hold, so every
// copy is patched.
func apiFind(t testing.TB, part, key []byte, check func(data []byte) bool) []int {
	t.Helper()
	var offs []int
	for i := 0; ; {
		j := bytes.Index(part[i:], key)
		if j < 0 {
			break
		}
		if o := i + j + len(key); o+16 <= len(part) && check(part[o:]) {
			offs = append(offs, o)
		}
		i += j + 1
	}
	if len(offs) == 0 {
		t.Fatalf("no record under key %x", key)
	}
	return offs
}

// apiPatchRecord applies patch to the catalog file or folder record of the named file in part,
// not following a final symbolic link; for a hard link it is the link's own record.
func apiPatchRecord(t testing.TB, part []byte, name string, patch func(rec []byte)) {
	t.Helper()
	r, err := apiOpen(t, part, Options{}).Record(name)
	if err != nil {
		t.Fatal(err)
	}
	if r.Link != nil {
		r = r.Link
	}
	u, err := nameToHFS(path.Base(name))
	if err != nil {
		t.Fatal(err)
	}
	key := make([]byte, 8+2*len(u))
	binary.BigEndian.PutUint16(key, uint16(6+2*len(u)))
	binary.BigEndian.PutUint32(key[2:], r.ParentID)
	binary.BigEndian.PutUint16(key[6:], uint16(len(u)))
	for i, c := range u {
		binary.BigEndian.PutUint16(key[8+2*i:], c)
	}
	for _, o := range apiFind(t, part, key, func(d []byte) bool {
		return (be16(d) == recFile || be16(d) == recFolder) && be32(d[8:]) == r.CNID
	}) {
		patch(part[o:])
	}
}

// apiPatchAttr applies patch to the inline attributes B-tree record of the named file's
// attribute attr in part.
func apiPatchAttr(t testing.TB, part []byte, name, attr string, patch func(rec []byte)) {
	t.Helper()
	r, err := apiOpen(t, part, Options{}).Record(name)
	if err != nil {
		t.Fatal(err)
	}
	u, err := attrNameToHFS(attr)
	if err != nil {
		t.Fatal(err)
	}
	key := make([]byte, 14+2*len(u))
	binary.BigEndian.PutUint16(key, uint16(12+2*len(u)))
	binary.BigEndian.PutUint32(key[4:], r.CNID)
	binary.BigEndian.PutUint16(key[12:], uint16(len(u)))
	for i, c := range u {
		binary.BigEndian.PutUint16(key[14+2*i:], c)
	}
	for _, o := range apiFind(t, part, key, func(d []byte) bool { return be32(d) == attrInline }) {
		patch(part[o:])
	}
}

// Offsets in a catalog file record.
const (
	apiRecOwnerFlags = 41
	apiRecSpecial    = 44
	apiRecData       = 88
	apiRecRsrc       = 168
	// Offsets in a fork: logical size, total blocks, the first extent's start and count.
	apiForkSize       = 0
	apiForkTotal      = 12
	apiForkStart      = 16
	apiForkBlockCount = 20
)

var errAPIRead = errors.New("injected read error")

// apiFailReader reads b; once armed, it fails every read after its budget of left reads.
type apiFailReader struct {
	b     []byte
	armed atomic.Bool
	left  atomic.Int64
}

func (r *apiFailReader) ReadAt(p []byte, off int64) (int, error) {
	if r.armed.Load() && r.left.Add(-1) < 0 {
		return 0, errAPIRead
	}
	return bytes.NewReader(r.b).ReadAt(p, off)
}

// apiSweep runs op on volumes over part, opened without a node cache, whose reads fail from the
// first read op makes on, then from the second, and so on until op succeeds: every read op makes
// fails once. A failure must surface as an error, never a panic or a success.
func apiSweep(t *testing.T, part []byte, op func(v *Volume) error) {
	t.Helper()
	for n := int64(0); n < 10000; n++ {
		r := &apiFailReader{b: part}
		v, err := Open(r, int64(len(part)), Options{CacheSize: -1})
		if err != nil {
			t.Fatal(err)
		}
		r.left.Store(n)
		r.armed.Store(true)
		err = op(v)
		if err == nil {
			if n == 0 {
				t.Fatal("op made no read")
			}
			return
		}
		if !errors.Is(err, errAPIRead) && !errors.Is(err, ErrCorrupt) {
			t.Fatalf("read %d failing: %v", n, err)
		}
	}
	t.Fatal("op does not succeed")
}

// apiCountdownCtx is a context that is canceled once its Err has been called left times.
type apiCountdownCtx struct {
	context.Context
	left atomic.Int64
}

func (c *apiCountdownCtx) Err() error {
	if c.left.Add(-1) < 0 {
		return context.Canceled
	}
	return nil
}

// apiCancelSweep runs op with a context canceled at its first check, then at its second, and so
// on until op succeeds.
func apiCancelSweep(t *testing.T, v *Volume, op func(v *Volume) error) {
	t.Helper()
	for n := int64(0); n < 10000; n++ {
		ctx := &apiCountdownCtx{Context: context.Background()}
		ctx.left.Store(n)
		err := op(v.WithContext(ctx))
		if err == nil {
			return
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled at check %d: %v", n, err)
		}
	}
	t.Fatal("op does not succeed")
}

func apiReadAll(v *Volume, name string) error {
	_, err := v.ReadFile(name)
	return err
}

func TestAPIReadFailures(t *testing.T) {
	part := apiPart(t, "hfsplus-apm")
	for _, tc := range []struct {
		name string
		op   func(v *Volume) error
	}{
		{"stat hard link", func(v *Volume) error { _, err := v.Stat("hard/link1.txt"); return err }},
		{"readdir hard links", func(v *Volume) error { _, err := v.ReadDir("hard"); return err }},
		{"stat compressed", func(v *Volume) error { _, err := v.Stat("compressed/made/type3-zlib-attr.txt"); return err }},
		{"lstat compressed", func(v *Volume) error { _, err := v.Lstat("compressed/made/type3-zlib-attr.txt"); return err }},
		{"open compressed", func(v *Volume) error {
			f, err := v.Open("compressed/made/type4-zlib-rsrc.txt")
			if err == nil {
				_, err = io.ReadAll(f)
			}
			return err
		}},
		{"read compressed", func(v *Volume) error { return apiReadAll(v, "compressed/made/type3-zlib-attr.txt") }},
		{"read through a symlink", func(v *Volume) error { return apiReadAll(v, "links/rel") }},
		{"readlink", func(v *Volume) error { _, err := v.ReadLink("links/rel"); return err }},
		{"attributes", func(v *Volume) error { _, err := v.Attributes("xattr/file.txt"); return err }},
		{"listxattr", func(v *Volume) error { _, err := v.ListXattr("xattr/file.txt"); return err }},
		{"getxattr fork", func(v *Volume) error { _, err := v.GetXattr("xattr/file.txt", "user.huge"); return err }},
		{"getxattr resource fork", func(v *Volume) error {
			_, err := v.GetXattr("rsrc/file.txt", XattrResourceFork)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) { apiSweep(t, part, tc.op) })
	}
	// The journaled image has fragmented.bin in the extents overflow file.
	t.Run("fragmented", func(t *testing.T) {
		apiSweep(t, apiPart(t, "jhfsplus-gpt"), func(v *Volume) error { return apiReadAll(v, "fragmented.bin") })
	})
}

func TestAPICancel(t *testing.T) {
	v := openImage(t, "jhfsplus-gpt", Options{CacheSize: -1})
	apiCancelSweep(t, v, func(v *Volume) error { return apiReadAll(v, "fragmented.bin") })
	apiCancelSweep(t, v, func(v *Volume) error { _, err := v.ReadDir("hard"); return err })
	apiCancelSweep(t, v, func(v *Volume) error { return apiReadAll(v, "links/rel") })
}

func TestAPIMode(t *testing.T) {
	symlink := Record{}
	copy(symlink.UserInfo[:], "slnkrhap")
	for _, tc := range []struct {
		r    Record
		want fs.FileMode
	}{
		// Mac OS 9 stored no BSD information.
		{Record{}, 0o644},
		{Record{IsFolder: true}, fs.ModeDir | 0o755},
		{symlink, fs.ModeSymlink | 0o644},
		{Record{BSD: BSDInfo{FileMode: modeRegular | 0o2755}}, fs.ModeSetgid | 0o755},
		{Record{BSD: BSDInfo{FileMode: modeChar | 0o600}}, fs.ModeDevice | fs.ModeCharDevice | 0o600},
		{Record{BSD: BSDInfo{FileMode: modeBlock | 0o640}}, fs.ModeDevice | 0o640},
		{Record{BSD: BSDInfo{FileMode: modeSocket | 0o777}}, fs.ModeSocket | 0o777},
		{Record{BSD: BSDInfo{FileMode: modeWhiteout}}, fs.ModeIrregular},
	} {
		if got := tc.r.Mode(); got != tc.want {
			t.Errorf("%+v: mode %v, want %v", tc.r.BSD, got, tc.want)
		}
	}
}

func TestAPIPathErrors(t *testing.T) {
	v := openImage(t, "hfsplus-apm", Options{})
	notExist := []func() error{
		func() error { _, err := v.Stat(strings.Repeat("x", 300)); return err },
		func() error { _, err := v.Lstat("nope"); return err },
		func() error { _, err := v.ReadLink("nope"); return err },
		func() error { _, err := v.ReadDir("nope"); return err },
		func() error { _, err := v.OpenResourceFork("nope"); return err },
		func() error { _, err := v.Attributes("nope"); return err },
		func() error { _, err := v.ListXattr("nope"); return err },
		func() error { _, err := v.GetXattr("nope", "user.x"); return err },
	}
	for i, f := range notExist {
		if err := f(); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%d: %v", i, err)
		}
	}
	if _, err := v.ReadFile("a"); !errors.Is(err, errIsDir) {
		t.Errorf("ReadFile of a folder: %v", err)
	}
	if _, err := v.OpenResourceFork("a"); !errors.Is(err, errIsDir) {
		t.Errorf("OpenResourceFork of a folder: %v", err)
	}
	if _, err := v.ReadDir("a/b/file.txt"); !errors.Is(err, ErrNotDir) {
		t.Errorf("ReadDir of a file: %v", err)
	}
}

// apiEOFReader returns io.EOF with the last bytes, as io.ReaderAt allows.
type apiEOFReader []byte

func (b apiEOFReader) ReadAt(p []byte, off int64) (int, error) {
	n := copy(p, b[off:])
	if off+int64(n) == int64(len(b)) {
		return n, io.EOF
	}
	return n, nil
}

func TestAPIFile(t *testing.T) {
	v := openImage(t, "hfsplus-apm", Options{})
	f, err := v.Open("a/b/file.txt")
	if err != nil {
		t.Fatal(err)
	}
	file := f.(*File)
	fi, _ := file.Stat()
	if s := fmt.Sprint(fi); !strings.Contains(s, "file.txt") {
		t.Errorf("FileInfo.String = %q", s)
	}
	if _, err := file.ReadAt(make([]byte, 1), -1); !errors.Is(err, errInvalidOffset) {
		t.Errorf("ReadAt(-1): %v", err)
	}
	if _, err := file.Seek(0, 42); !errors.Is(err, fs.ErrInvalid) {
		t.Errorf("Seek whence 42: %v", err)
	}
	if _, err := file.Seek(-1, io.SeekStart); !errors.Is(err, errInvalidOffset) {
		t.Errorf("Seek(-1): %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	closed := []func() error{
		func() error { _, err := file.Stat(); return err },
		func() error { _, err := file.Read(make([]byte, 1)); return err },
		func() error { _, err := file.ReadAt(make([]byte, 1), 0); return err },
		func() error { _, err := file.Seek(0, io.SeekStart); return err },
		file.Close,
	}
	for i, f := range closed {
		if err := f(); !errors.Is(err, fs.ErrClosed) {
			t.Errorf("closed file %d: %v", i, err)
		}
	}

	// A reader that reports io.EOF along with the last bytes does not end Read early.
	e := &File{path: "x", info: &fileInfo{name: "x", rec: &Record{}, size: 4}, r: apiEOFReader("abcd")}
	if n, err := e.Read(make([]byte, 10)); n != 4 || err != nil {
		t.Errorf("Read = %d, %v", n, err)
	}
	if n, err := e.Read(make([]byte, 10)); n != 0 || err != io.EOF {
		t.Errorf("Read at the end = %d, %v", n, err)
	}
}

func TestAPIDir(t *testing.T) {
	v := openImage(t, "hfsplus-apm", Options{})
	f, err := v.Open("a")
	if err != nil {
		t.Fatal(err)
	}
	d := f.(fs.ReadDirFile)
	if _, err := d.Read(make([]byte, 1)); !errors.Is(err, errIsDir) {
		t.Errorf("Read of a directory: %v", err)
	}
	es, err := d.ReadDir(-1)
	if err != nil || len(es) != 1 {
		t.Fatalf("ReadDir = %v, %v", es, err)
	}
	if s := fmt.Sprint(es[0]); !strings.Contains(s, "b/") {
		t.Errorf("DirEntry.String = %q", s)
	}
	if _, err := d.Stat(); err != nil {
		t.Error(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	closed := []func() error{
		func() error { _, err := d.Stat(); return err },
		func() error { _, err := d.ReadDir(-1); return err },
		d.Close,
	}
	for i, f := range closed {
		if err := f(); !errors.Is(err, fs.ErrClosed) {
			t.Errorf("closed directory %d: %v", i, err)
		}
	}
}

func TestAPICorruptHardLink(t *testing.T) {
	part := apiPart(t, "hfsplus-apm")
	apiPatchRecord(t, part, "hard/link1.txt", func(rec []byte) {
		binary.BigEndian.PutUint32(rec[apiRecSpecial:], 0x7FFFFFF0)
	})
	v := apiOpen(t, part, Options{})
	if _, err := v.Stat("hard/link1.txt"); !errors.Is(err, ErrCorrupt) {
		t.Errorf("Stat of a hard link to nothing: %v", err)
	}
	if _, err := v.ReadDir("hard"); !errors.Is(err, ErrCorrupt) {
		t.Errorf("ReadDir with a hard link to nothing: %v", err)
	}
}

func TestAPICorruptSymlinks(t *testing.T) {
	part := apiPart(t, "hfsplus-apm")
	// Too long for a target.
	apiPatchRecord(t, part, "links/rel", func(rec []byte) {
		binary.BigEndian.PutUint64(rec[apiRecData+apiForkSize:], maxSymlinkSize+1)
	})
	// More bytes than its blocks hold.
	apiPatchRecord(t, part, "links/abs", func(rec []byte) {
		binary.BigEndian.PutUint32(rec[apiRecData+apiForkTotal:], 0)
	})
	// Empty.
	apiPatchRecord(t, part, "links/chain", func(rec []byte) {
		binary.BigEndian.PutUint64(rec[apiRecData+apiForkSize:], 0)
	})
	// Blocks no extent covers.
	apiPatchRecord(t, part, "links/dir", func(rec []byte) {
		binary.BigEndian.PutUint32(rec[apiRecData+apiForkBlockCount:], 0)
	})
	v := apiOpen(t, part, Options{})
	for _, name := range []string{"links/rel", "links/abs", "links/dir"} {
		if _, err := v.ReadLink(name); !errors.Is(err, ErrCorrupt) {
			t.Errorf("ReadLink(%s): %v", name, err)
		}
	}
	if _, err := v.ReadFile("links/dir/b/file.txt"); !errors.Is(err, ErrCorrupt) {
		t.Errorf("through a corrupt symbolic link: %v", err)
	}
	if _, err := v.ReadFile("links/chain"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("through an empty symbolic link: %v", err)
	}
}

func TestAPICorruptForks(t *testing.T) {
	part := apiPart(t, "hfsplus-apm")
	h := decodeVolumeHeader(part[headerOffset:])
	// More bytes than its blocks hold.
	apiPatchRecord(t, part, "a/b/file.txt", func(rec []byte) {
		binary.BigEndian.PutUint64(rec[apiRecData+apiForkSize:], 1<<40)
	})
	// An extent past the volume's end.
	apiPatchRecord(t, part, "modes/exec", func(rec []byte) {
		binary.BigEndian.PutUint32(rec[apiRecData+apiForkStart:], h.TotalBlocks)
	})
	// An extent larger than the fork.
	apiPatchRecord(t, part, "modes/private", func(rec []byte) {
		binary.BigEndian.PutUint32(rec[apiRecData+apiForkBlockCount:], 2)
	})
	// A resource fork too large to return as an attribute, and one larger than its blocks.
	apiPatchRecord(t, part, "rsrc/file.txt", func(rec []byte) {
		binary.BigEndian.PutUint64(rec[apiRecRsrc+apiForkSize:], maxXattrSize+1)
	})
	apiPatchRecord(t, part, "rsrc/only-rsrc", func(rec []byte) {
		binary.BigEndian.PutUint64(rec[apiRecRsrc+apiForkSize:], uint64(h.BlockSize)+1)
	})
	v := apiOpen(t, part, Options{})
	for _, name := range []string{"a/b/file.txt", "modes/exec", "modes/private"} {
		if _, err := v.Open(name); !errors.Is(err, ErrCorrupt) {
			t.Errorf("Open(%s): %v", name, err)
		}
	}
	if _, err := v.GetXattr("rsrc/file.txt", XattrResourceFork); !errors.Is(err, ErrUnsupported) {
		t.Errorf("a large resource fork as an attribute: %v", err)
	}
	if _, err := v.OpenResourceFork("rsrc/file.txt"); !errors.Is(err, ErrCorrupt) {
		t.Errorf("OpenResourceFork of a fork larger than its blocks: %v", err)
	}
	if _, err := v.GetXattr("rsrc/only-rsrc", XattrResourceFork); !errors.Is(err, ErrCorrupt) {
		t.Errorf("a resource fork larger than its blocks as an attribute: %v", err)
	}
}

func TestAPICorruptDecmpfs(t *testing.T) {
	part := apiPart(t, "hfsplus-apm")
	// A decmpfs attribute recast as a fork attribute of more than the attribute may hold.
	apiPatchAttr(t, part, "compressed/made/type1-raw-attr.txt", XattrDecmpfs, func(rec []byte) {
		binary.BigEndian.PutUint32(rec, attrFork)
		binary.BigEndian.PutUint64(rec[8:], maxDecmpfsAttr+1)
	})
	// A decmpfs header without its magic.
	apiPatchAttr(t, part, "compressed/made/type3-zlib-attr.txt", XattrDecmpfs, func(rec []byte) {
		copy(rec[16:], "XXXX")
	})
	v := apiOpen(t, part, Options{})
	for _, name := range []string{"compressed/made/type1-raw-attr.txt", "compressed/made/type3-zlib-attr.txt"} {
		if _, err := v.Stat(name); !errors.Is(err, ErrCorrupt) {
			t.Errorf("Stat(%s): %v", name, err)
		}
	}
}
