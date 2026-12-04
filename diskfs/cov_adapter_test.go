package hfsdiskfs

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/diskfs/go-diskfs/filesystem"

	"netztronaut.de/go-hfsplus/apm"
	"netztronaut.de/go-hfsplus/hfsplus"
)

// loadDisk returns the jhfsplus-apm fixture, and the same bytes as a file in a temporary
// directory, opened for reading, as go-diskfs hands a backend.File to a table.
func loadDisk(t *testing.T) ([]byte, *os.File) {
	t.Helper()
	f, err := os.Open("../testdata/images/jhfsplus-apm.img.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	disk, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return disk, writeDisk(t, disk)
}

func writeDisk(t *testing.T, disk []byte) *os.File {
	t.Helper()
	name := filepath.Join(t.TempDir(), "disk.img")
	if err := os.WriteFile(name, disk, 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func TestTable(t *testing.T) {
	disk, f := loadDisk(t)
	size := int64(len(disk))
	table, err := ReadTable(f, size)
	if err != nil {
		t.Fatal(err)
	}
	if table.Type() != "apm" || table.UUID() != "" {
		t.Errorf("type %q, UUID %q", table.Type(), table.UUID())
	}
	if err := table.Repair(uint64(size)); !errors.Is(err, filesystem.ErrReadonlyFilesystem) {
		t.Errorf("Repair: %v", err)
	}

	for i, p := range table.GetPartitions() {
		pp := p.(*Partition)
		if p.GetIndex() != i+1 || p.UUID() != "" || p.Label() != pp.Name {
			t.Errorf("partition %d: index %d, UUID %q, label %q", i, p.GetIndex(), p.UUID(), p.Label())
		}
		var out bytes.Buffer
		n, err := p.ReadContents(f, &out)
		if err != nil || n != p.GetSize() || !bytes.Equal(out.Bytes(), disk[p.GetStart():p.GetStart()+p.GetSize()]) {
			t.Errorf("ReadContents %d: %d bytes, %v", p.GetIndex(), n, err)
		}
		if n, err := p.WriteContents(nil, nil); n != 0 || !errors.Is(err, filesystem.ErrReadonlyFilesystem) {
			t.Errorf("WriteContents %d: %d, %v", p.GetIndex(), n, err)
		}
	}

	if err := table.Verify(f, uint64(size)); err != nil {
		t.Errorf("Verify against the same disk: %v", err)
	}
	// Tables the disk does not match: one with no entries, and one whose entry 2 differs from
	// the disk's in a reserved byte.
	if err := (&Table{Map: &apm.Map{}}).Verify(f, uint64(size)); err == nil || !strings.Contains(err.Error(), "table 0") {
		t.Errorf("Verify against a table with no entries: %v", err)
	}
	changed := bytes.Clone(disk)
	changed[int(table.Map.EntrySize)*2+500] ^= 0xff
	if err := table.Verify(writeDisk(t, changed), uint64(size)); err == nil || !strings.Contains(err.Error(), "entry 2 differs") {
		t.Errorf("Verify against a changed entry: %v", err)
	}
	zeros := writeDisk(t, make([]byte, 4096))
	if err := table.Verify(zeros, 4096); !errors.Is(err, apm.ErrNoMap) {
		t.Errorf("Verify against no map: %v", err)
	}
	if _, err := ReadTable(zeros, 4096); !errors.Is(err, apm.ErrNoMap) {
		t.Errorf("ReadTable of no map: %v", err)
	}
}

// switchReader reads from r until fail is set.
type switchReader struct {
	r    io.ReaderAt
	fail atomic.Bool
}

var errSwitched = errors.New("reads switched off")

func (s *switchReader) ReadAt(p []byte, off int64) (int, error) {
	if s.fail.Load() {
		return 0, errSwitched
	}
	return s.r.ReadAt(p, off)
}

func TestFileSystem(t *testing.T) {
	disk, _ := loadDisk(t)
	table, err := ReadTable(bytes.NewReader(disk), int64(len(disk)))
	if err != nil {
		t.Fatal(err)
	}
	hfs := table.Map.Find(apm.TypeHFS)
	sr := &switchReader{r: hfs.Section()}
	// No node cache, so that every lookup reads the disk.
	fsys, err := OpenFileSystem(sr, hfs.Length, hfsplus.Options{CacheSize: -1})
	if err != nil {
		t.Fatal(err)
	}
	if err := fsys.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}

	for name, err := range map[string]error{
		"Mknod":    fsys.Mknod("x", 0, 0),
		"Link":     fsys.Link("x", "y"),
		"Symlink":  fsys.Symlink("x", "y"),
		"Chmod":    fsys.Chmod("x", 0),
		"Chown":    fsys.Chown("x", 0, 0),
		"Chtimes":  fsys.Chtimes("x", time.Time{}, time.Time{}, time.Time{}),
		"Rename":   fsys.Rename("x", "y"),
		"Remove":   fsys.Remove("x"),
		"SetLabel": fsys.SetLabel("x"),
	} {
		if !errors.Is(err, filesystem.ErrReadonlyFilesystem) {
			t.Errorf("%s: %v", name, err)
		}
	}

	h, err := fsys.OpenFile("a/b/file.txt", os.O_RDONLY)
	if err != nil {
		t.Fatal(err)
	}
	all, err := io.ReadAll(h)
	if err != nil || len(all) == 0 {
		t.Fatalf("Read: %q, %v", all, err)
	}
	if off, err := h.Seek(1, io.SeekStart); err != nil || off != 1 {
		t.Errorf("Seek: %d, %v", off, err)
	}
	rest, err := io.ReadAll(h)
	if err != nil || !bytes.Equal(rest, all[1:]) {
		t.Errorf("Read after Seek: %q, %v", rest, err)
	}
	d, err := fsys.OpenFile("a/b", os.O_RDONLY)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Seek(0, io.SeekStart); err == nil {
		t.Error("a directory seeked")
	}
	if _, err := fsys.OpenFile("a/b/missing", os.O_RDONLY); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("OpenFile of a missing file: %v", err)
	}

	// With the disk gone the volume name cannot be read.
	sr.fail.Store(true)
	if l := fsys.Label(); l != "" {
		t.Errorf("Label with failing reads = %q", l)
	}

	if _, err := OpenFileSystem(bytes.NewReader(make([]byte, 4096)), 4096, hfsplus.Options{}); err == nil {
		t.Error("OpenFileSystem opened zeros")
	}
}
