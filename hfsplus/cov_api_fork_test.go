package hfsplus

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
)

// apiFork returns a fork of twelve 512-byte blocks on a 16-block volume whose catalog record
// fills all eight extent slots with the first eight blocks, so the rest comes from more.
func apiFork(t *testing.T, more func(ctx context.Context, start uint32) (*[8]Extent, error)) *fork {
	t.Helper()
	v := &volume{blockSize: 512, totalBlocks: 16, dev: &device{r: bytes.NewReader(make([]byte, 16*512)), size: 16 * 512}}
	fd := ForkData{LogicalSize: 12 * 512, TotalBlocks: 12}
	for i := range fd.Extents {
		fd.Extents[i] = Extent{StartBlock: uint32(i), BlockCount: 1}
	}
	f, err := v.newFork("test fork", fd, more)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestAPIForkOverflow(t *testing.T) {
	ctx := context.Background()
	p := make([]byte, 512)
	for _, tc := range []struct {
		name string
		more func(context.Context, uint32) (*[8]Extent, error)
		want error
	}{
		{"no record", func(context.Context, uint32) (*[8]Extent, error) { return nil, nil }, ErrCorrupt},
		{"error", func(context.Context, uint32) (*[8]Extent, error) { return nil, errAPIRead }, errAPIRead},
		{"past the volume", func(context.Context, uint32) (*[8]Extent, error) {
			return &[8]Extent{{StartBlock: 15, BlockCount: 4}}, nil
		}, ErrCorrupt},
		{"empty record", func(context.Context, uint32) (*[8]Extent, error) { return &[8]Extent{}, nil }, ErrCorrupt},
	} {
		f := apiFork(t, tc.more)
		if _, err := f.readAt(ctx, p, 8*512); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}

	// A chain of records without end stops at maxExtentRecords.
	f := apiFork(t, func(context.Context, uint32) (*[8]Extent, error) {
		return &[8]Extent{{StartBlock: 8, BlockCount: 1}}, nil
	})
	f.records = maxExtentRecords
	if _, err := f.readAt(ctx, p, 8*512); !errors.Is(err, ErrCorrupt) {
		t.Errorf("endless extent records: %v", err)
	}

	// The last four blocks in one record.
	f = apiFork(t, func(_ context.Context, start uint32) (*[8]Extent, error) {
		return &[8]Extent{{StartBlock: start, BlockCount: 4}}, nil
	})
	if n, err := f.readAt(ctx, make([]byte, 1024), 11*512); n != 512 || err != io.EOF {
		t.Errorf("read across the end = %d, %v", n, err)
	}
	if n, err := f.readAt(ctx, p, 12*512); n != 0 || err != io.EOF {
		t.Errorf("read at the end = %d, %v", n, err)
	}
	if _, err := f.readAt(ctx, p, -1); !errors.Is(err, errInvalidOffset) {
		t.Errorf("read at -1: %v", err)
	}
}

// apiShortReader reads one byte less than asked, with err.
type apiShortReader struct{ err error }

func (r apiShortReader) ReadAt(p []byte, off int64) (int, error) { return len(p) - 1, r.err }

func TestAPIDevice(t *testing.T) {
	d := &device{r: bytes.NewReader(make([]byte, 4096)), size: 1024}
	p := make([]byte, 512)
	for _, off := range []int64{-1, 1025} {
		if _, err := d.ReadAt(p, off); !errors.Is(err, io.EOF) {
			t.Errorf("ReadAt(%d): %v", off, err)
		}
	}
	if n, err := d.ReadAt(p, 768); n != 256 || err != io.EOF {
		t.Errorf("ReadAt across the end = %d, %v", n, err)
	}
	if err := d.readFull(p, 768, "test"); !errors.Is(err, ErrCorrupt) {
		t.Errorf("readFull across the end: %v", err)
	}
	d.r = apiShortReader{}
	if n, err := d.ReadAt(p, 0); n != 511 || err != io.ErrUnexpectedEOF {
		t.Errorf("short read = %d, %v", n, err)
	}
}

func TestAPIDeviceOverlay(t *testing.T) {
	v := openImage(t, "dirty-jhfsplus-apm", Options{})
	d := v.dev
	unit := d.unit
	// A replaced block after one that is not.
	var blk int64 = -1
	for _, b := range d.overlayBlocks() {
		if _, ok := d.overlay[b-1]; b > 0 && !ok {
			blk = b
			break
		}
	}
	if blk < 0 {
		t.Fatal("no replaced block follows a plain one")
	}
	got := make([]byte, 2*unit)
	if _, err := d.ReadAt(got, (blk-1)*unit); err != nil {
		t.Fatal(err)
	}
	want := make([]byte, 2*unit)
	d.r.ReadAt(want[:unit], (blk-1)*unit)
	d.ReadAt(want[unit:], blk*unit)
	if !bytes.Equal(got, want) {
		t.Error("a read across a replaced block differs from its parts")
	}

	// Errors reading the partition and the journal.
	short := *d
	for _, err := range []error{nil, errAPIRead} {
		short.r = apiShortReader{err: err}
		if _, rerr := short.ReadAt(got, (blk-1)*unit); rerr == nil || err != nil && rerr != err {
			t.Errorf("short partition read with %v: %v", err, rerr)
		}
	}
	jnl := *d.jnl
	jnl.r = apiShortReader{err: errAPIRead}
	failing := *d
	failing.jnl = &jnl
	if _, err := failing.ReadAt(got[:unit], blk*unit); !errors.Is(err, errAPIRead) {
		t.Errorf("failing journal read: %v", err)
	}
}

func TestAPIErrors(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
		is   error
	}{
		{corruptNode("catalog B-tree", 7, "bad key"), "hfsplus: corrupt catalog B-tree node 7: bad key", ErrCorrupt},
		{corrupt("journal", 12, "bad"), "hfsplus: corrupt journal at offset 12: bad", ErrCorrupt},
		{corruptNode("attributes B-tree", 0, "bad header"), "hfsplus: corrupt attributes B-tree node 0: bad header", ErrCorrupt},
		// A B-tree inconsistency that is not within one node names none.
		{corrupt("catalog B-tree", -1, "loop"), "hfsplus: corrupt catalog B-tree: loop", ErrCorrupt},
		{&CorruptError{Structure: "volume header", Offset: -1}, "hfsplus: corrupt volume header", ErrCorrupt},
		{unsupported("type %d", 9), "hfsplus: unsupported: type 9", ErrUnsupported},
	} {
		if got := tc.err.Error(); got != tc.want {
			t.Errorf("Error() = %q, want %q", got, tc.want)
		}
		if !errors.Is(tc.err, tc.is) {
			t.Errorf("%v is not %v", tc.err, tc.is)
		}
	}
}
