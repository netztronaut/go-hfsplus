package hfsplus

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"sync/atomic"
	"testing"
)

var errVolInjected = errors.New("injected read failure")

// volFailingReader fails every read after the first n. With short it fails as io.ReaderAt
// forbids, with a short read and a nil error.
type volFailingReader struct {
	r     io.ReaderAt
	n     atomic.Int64
	short bool
}

func (f *volFailingReader) ReadAt(p []byte, off int64) (int, error) {
	if f.n.Add(-1) < 0 {
		if f.short {
			return 0, nil
		}
		return 0, errVolInjected
	}
	return f.r.ReadAt(p, off)
}

// volCountdownCtx is a context that is done from its n+1st Err call on.
type volCountdownCtx struct {
	context.Context
	n atomic.Int64
}

func (c *volCountdownCtx) Err() error {
	if c.n.Add(-1) < 0 {
		return context.Canceled
	}
	return nil
}

// volPartition returns a copy of a fixture's HFS+ partition.
func volPartition(t testing.TB, name string) []byte {
	t.Helper()
	disk := loadImage(t, name)
	off, size := partitionOf(t, disk)
	return bytes.Clone(disk[off : off+size])
}

// volWrapped embeds a fixture's partition in an HFS wrapper, as TestWrapper does.
func volWrapped(t testing.TB, name string) []byte {
	t.Helper()
	inner := volPartition(t, name)
	const alBlSt, alBlkSiz, embedStart = 16, 4096, 2
	embOff := alBlSt*512 + embedStart*alBlkSiz
	part := make([]byte, embOff+len(inner)+alBlkSiz)
	copy(part[embOff:], inner)
	mdb := part[headerOffset:]
	copy(mdb, "BD")
	binary.BigEndian.PutUint32(mdb[20:], alBlkSiz)
	binary.BigEndian.PutUint16(mdb[28:], alBlSt)
	copy(mdb[124:], "H+")
	binary.BigEndian.PutUint16(mdb[126:], embedStart)
	binary.BigEndian.PutUint16(mdb[128:], uint16(len(inner)/alBlkSiz))
	return part
}

// TestVolOpenReadFailures fails Open's reads one after the other, on a clean journaled volume, on
// one whose journal Open replays, and on one in an HFS wrapper: every failure is an error, and
// Open succeeds once enough reads do.
func TestVolOpenReadFailures(t *testing.T) {
	for _, tc := range []struct {
		name  string
		part  []byte
		short bool
	}{
		{"journaled", volPartition(t, "jhfsplus-apm"), false},
		{"dirty", volPartition(t, "dirty-jhfsplus-apm"), false},
		{"dirty-short", volPartition(t, "dirty-jhfsplus-apm"), true},
		{"wrapped", volWrapped(t, "jhfsplus-apm"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for n := int64(0); ; n++ {
				if n > 10000 {
					t.Fatal("Open still fails after 10000 reads")
				}
				r := &volFailingReader{r: bytes.NewReader(tc.part), short: tc.short}
				r.n.Store(n)
				v, err := Open(r, int64(len(tc.part)), Options{CacheSize: -1})
				if err == nil {
					if n == 0 || v.Journal().Err != nil {
						t.Fatalf("Open with %d reads: %+v", n, v.Journal())
					}
					t.Logf("Open takes %d reads", n)
					return
				}
				if !tc.short && !errors.Is(err, errVolInjected) && !errors.Is(err, ErrCorrupt) {
					t.Errorf("read %d fails: %v", n, err)
				}
			}
		})
	}
}

// TestVolOpenCanceled ends OpenContext's context at each check in turn.
func TestVolOpenCanceled(t *testing.T) {
	for _, name := range []string{"jhfsplus-apm", "hfsplus-apm"} {
		part := volPartition(t, name)
		for n := int64(0); ; n++ {
			if n > 10000 {
				t.Fatal("OpenContext still fails after 10000 checks")
			}
			ctx := &volCountdownCtx{Context: context.Background()}
			ctx.n.Store(n)
			_, err := OpenContext(ctx, bytes.NewReader(part), int64(len(part)), Options{})
			if err == nil {
				break
			}
			if !errors.Is(err, context.Canceled) && !errors.Is(err, ErrCorrupt) {
				t.Errorf("%s: check %d fails: %v", name, n, err)
			}
		}
	}
}

// TestVolCheckHeader damages each field checkHeader checks.
func TestVolCheckHeader(t *testing.T) {
	put := binary.BigEndian.PutUint32
	for _, tc := range []struct {
		name string
		edit func(h []byte)
		want error
	}{
		{"hfsplus-v5", func(h []byte) { h[3] = 5 }, ErrUnsupported},
		{"hfsx-v4", func(h []byte) { copy(h, "HX"); h[3] = 4 }, ErrUnsupported},
		{"block-size-zero", func(h []byte) { put(h[40:], 0) }, ErrCorrupt},
		{"block-size-odd", func(h []byte) { put(h[40:], 3072) }, ErrCorrupt},
		{"too-many-blocks", func(h []byte) { put(h[44:], 1<<30) }, ErrCorrupt},
		{"free-blocks", func(h []byte) { put(h[48:], volBE32(h[44:])+1) }, ErrCorrupt},
		{"no-catalog", func(h []byte) { put(h[272+12:], 0) }, ErrCorrupt},
		{"no-extents", func(h []byte) { put(h[192+12:], 0) }, ErrCorrupt},
		{"journal-info-block", func(h []byte) {
			put(h[4:], volBE32(h[4:])|VolumeJournaled)
			put(h[12:], volBE32(h[44:]))
		}, ErrCorrupt},
		{"extents-size", func(h []byte) { binary.BigEndian.PutUint64(h[192:], 1<<40) }, ErrCorrupt},
		{"catalog-size", func(h []byte) { binary.BigEndian.PutUint64(h[272:], 1<<40) }, ErrCorrupt},
		{"attributes-size", func(h []byte) { binary.BigEndian.PutUint64(h[352:], 1<<40) }, ErrCorrupt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			part := volPartition(t, "hfsplus-apm")
			tc.edit(part[headerOffset:])
			if _, err := Open(bytes.NewReader(part), int64(len(part)), Options{}); !errors.Is(err, tc.want) {
				t.Errorf("Open: %v, want %v", err, tc.want)
			}
		})
	}
}

func volBE32(b []byte) uint32 { return binary.BigEndian.Uint32(b) }

// TestVolAttributesTree damages the attributes B-tree's header node.
func TestVolAttributesTree(t *testing.T) {
	part := volPartition(t, "hfsplus-apm")
	h := decodeVolumeHeader(part[headerOffset:])
	if h.AttributesFile.TotalBlocks == 0 {
		t.Fatal("the fixture has no attributes file")
	}
	part[int64(h.AttributesFile.Extents[0].StartBlock)*int64(h.BlockSize)+8] = 0 // an index node
	if _, err := Open(bytes.NewReader(part), int64(len(part)), Options{}); !errors.Is(err, ErrCorrupt) {
		t.Errorf("Open: %v", err)
	}
}

// TestVolWrapperChecks damages the HFS wrapper's Master Directory Block.
func TestVolWrapperChecks(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(mdb []byte)
	}{
		{"block-size-zero", func(mdb []byte) { binary.BigEndian.PutUint32(mdb[20:], 0) }},
		{"block-size-odd", func(mdb []byte) { binary.BigEndian.PutUint32(mdb[20:], 1000) }},
		{"embed-small", func(mdb []byte) { binary.BigEndian.PutUint16(mdb[128:], 0) }},
		{"embed-past", func(mdb []byte) { binary.BigEndian.PutUint16(mdb[126:], 0x8000) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			part := volWrapped(t, "hfsplus-apm")
			tc.edit(part[headerOffset:])
			if _, err := Open(bytes.NewReader(part), int64(len(part)), Options{}); !errors.Is(err, ErrCorrupt) {
				t.Errorf("Open: %v", err)
			}
		})
	}
}

// volCatalogPatch finds every leaf record in the catalog file of part whose key is key and
// whose data starts with typ, and calls edit with the record's data.
func volCatalogPatch(t testing.TB, part []byte, key []byte, typ uint16, edit func(data []byte)) {
	t.Helper()
	h := decodeVolumeHeader(part[headerOffset:])
	found := 0
	for _, e := range h.CatalogFile.Extents {
		start := int64(e.StartBlock) * int64(h.BlockSize)
		region := part[start : start+int64(e.BlockCount)*int64(h.BlockSize)]
		for i := 0; ; {
			k := bytes.Index(region[i:], key)
			if k < 0 {
				break
			}
			i += k + len(key)
			if binary.BigEndian.Uint16(region[i:]) == typ {
				edit(region[i:])
				found++
			}
		}
	}
	if found == 0 {
		t.Fatalf("no catalog record with key %x", key)
	}
}

// volCatalogKey is the bytes of a catalog key: its length, the parent CNID and the name.
func volCatalogKey(parent uint32, name string) []byte {
	b := binary.BigEndian.AppendUint16(nil, uint16(6+2*len(name)))
	b = binary.BigEndian.AppendUint32(b, parent)
	b = binary.BigEndian.AppendUint16(b, uint16(len(name)))
	for _, u := range utf16Of(name) {
		b = binary.BigEndian.AppendUint16(b, u)
	}
	return b
}

// TestVolRootIsFile points the root folder's thread record at a file that claims CNID 2.
func TestVolRootIsFile(t *testing.T) {
	part := volPartition(t, "hfsplus-apm")
	volCatalogPatch(t, part, volCatalogKey(CNIDRootFolder, ""), recFolderThread, func(d []byte) {
		binary.BigEndian.PutUint32(d[4:], CNIDRootFolder)
		copy(d[8:], volCatalogKey(0, "empty-file")[6:])
	})
	volCatalogPatch(t, part, volCatalogKey(CNIDRootFolder, "empty-file"), recFile, func(d []byte) {
		binary.BigEndian.PutUint32(d[8:], CNIDRootFolder)
	})
	if _, err := Open(bytes.NewReader(part), int64(len(part)), Options{}); !errors.Is(err, ErrCorrupt) {
		t.Errorf("Open: %v", err)
	}
}

// TestVolCanceledQueries asks Name and Blessed through a view whose context is done.
func TestVolCanceledQueries(t *testing.T) {
	v := openImage(t, "hfsplus-apm", Options{CacheSize: -1})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := v.WithContext(ctx)
	if _, err := c.Name(); !errors.Is(err, context.Canceled) {
		t.Errorf("Name: %v", err)
	}
	if _, _, err := c.Blessed(); !errors.Is(err, context.Canceled) {
		t.Errorf("Blessed: %v", err)
	}
	if name, err := v.Name(); err != nil || name != "hfsplus-apm" {
		t.Errorf("Name: %q, %v", name, err)
	}
	b, ok, err := v.Blessed()
	if err != nil || !ok || b.SystemFolderPath != "System/Library/CoreServices" || b.BootFilePath != "System/Library/CoreServices/BootX" {
		t.Errorf("Blessed: %+v, %v, %v", b, ok, err)
	}
}

// TestVolDecompressors replaces a built-in decompressor: the volume uses the one given.
func TestVolDecompressors(t *testing.T) {
	const name = "compressed/made/type3-zlib-attr.txt"
	want, err := openImage(t, "hfsplus-apm", Options{}).ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	v := openImage(t, "hfsplus-apm", Options{Decompressors: map[uint32]Decompressor{
		3: func(dst, src []byte) (int, error) {
			calls.Add(1)
			return decompressZlib(dst, src)
		},
	}})
	got, err := v.ReadFile(name)
	if err != nil || !bytes.Equal(got, want) || calls.Load() == 0 {
		t.Errorf("ReadFile: %d bytes, %v, %d calls", len(got), err, calls.Load())
	}
	if _, err := fs.Stat(v, name); err != nil {
		t.Error(err)
	}
}
