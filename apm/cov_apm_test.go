package apm

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"testing"
)

// shortReader returns n bytes of every read, with a nil error, as a reader may.
type shortReader struct{ n int }

func (r shortReader) ReadAt(p []byte, off int64) (int, error) { return min(r.n, len(p)), nil }

// failReader fails every read.
type failReader struct{ err error }

func (r failReader) ReadAt(p []byte, off int64) (int, error) { return 0, r.err }

// TestReadErrors reads disks whose bytes end before the size Read is given, so that each read of
// the DDR, the signature, the first entry and a later entry in turn comes up short.
func TestReadErrors(t *testing.T) {
	const size = 1 << 20
	d := synth(size, 512, 512, 512, [][2]uint32{{1, 63}, {64, 10}}, []string{TypePartitionMap, TypeHFS})
	for _, n := range []int{100, 512, 600, 1100} {
		if _, err := Read(bytes.NewReader(d[:n]), size); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("disk cut at %d: %v", n, err)
		}
	}
	if _, err := Read(shortReader{n: 10}, size); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("short reads without an error: %v", err)
	}
	errDisk := errors.New("disk error")
	if _, err := Read(failReader{errDisk}, size); !errors.Is(err, errDisk) || !strings.Contains(err.Error(), "reading 512 bytes at 0") {
		t.Errorf("failing disk: %v", err)
	}
}

func TestEntryError(t *testing.T) {
	const size = 1 << 20
	d := synth(size, 512, 512, 512, [][2]uint32{{1, 63}}, []string{TypePartitionMap})
	copy(d[512+16:], "Apple\x00\x00\x00")
	binary.BigEndian.PutUint32(d[512+4:], 0)
	_, err := Read(bytes.NewReader(d), size)
	var ee *EntryError
	if !errors.As(err, &ee) || !errors.Is(err, ErrCorrupt) || ee.Index != 1 || ee.Name != "Apple" {
		t.Fatalf("map block count 0: %v", err)
	}
	if want := `apm: entry 1 ("Apple"): apm: corrupt partition map: map block count is 0`; err.Error() != want {
		t.Errorf("Error() = %q, want %q", err.Error(), want)
	}
}

func TestOldMapFormat(t *testing.T) {
	const size = 1 << 20
	d := make([]byte, size)
	copy(d[512:], "TS")
	if _, err := Read(bytes.NewReader(d), size); !errors.Is(err, ErrUnsupported) {
		t.Errorf("TS map: %v", err)
	}
}

func TestDrivers(t *testing.T) {
	const size = 1 << 20
	d := synth(size, 512, 512, 512, [][2]uint32{{1, 63}, {64, 10}}, []string{TypePartitionMap, TypeDriver43})
	binary.BigEndian.PutUint16(d[16:], 2)
	binary.BigEndian.PutUint32(d[18:], 64)
	binary.BigEndian.PutUint16(d[22:], 10)
	binary.BigEndian.PutUint16(d[24:], 1)
	binary.BigEndian.PutUint32(d[26:], 74)
	binary.BigEndian.PutUint16(d[30:], 3)
	binary.BigEndian.PutUint16(d[32:], 0x701)
	m, err := Read(bytes.NewReader(d), size)
	if err != nil {
		t.Fatal(err)
	}
	want := []Driver{{Block: 64, Size: 10, Type: 1}, {Block: 74, Size: 3, Type: 0x701}}
	if len(m.Drivers) != 2 || m.Drivers[0] != want[0] || m.Drivers[1] != want[1] {
		t.Errorf("drivers %+v, want %+v", m.Drivers, want)
	}
	// A count past what the block holds is clipped to the 61 descriptors that fit.
	binary.BigEndian.PutUint16(d[16:], 0xffff)
	if m, err = Read(bytes.NewReader(d), size); err != nil || len(m.Drivers) != 61 {
		t.Errorf("driver count 0xffff: %v, %d drivers", err, len(m.Drivers))
	}
}

// TestSmallOpticalDisk reads a disk with a 2048-byte DDR too small to hold a map at 2048-byte
// strides; the 512-byte stride is still tried.
func TestSmallOpticalDisk(t *testing.T) {
	const size = 2048
	d := synth(size, 2048, 512, 512, [][2]uint32{{1, 3}}, []string{TypePartitionMap})
	m, err := Read(bytes.NewReader(d), size)
	if err != nil || m.EntrySize != 512 || len(m.Partitions) != 1 {
		t.Fatalf("%v, %+v", err, m)
	}
}

// TestMapWithoutOwnEntry reads a map that has no Apple_partition_map entry: the unit is the
// stride.
func TestMapWithoutOwnEntry(t *testing.T) {
	const size = 1 << 20
	d := synth(size, 512, 512, 512, [][2]uint32{{64, 10}}, []string{TypeHFS})
	m, err := Read(bytes.NewReader(d), size)
	if err != nil || m.Unit != 512 || m.Partitions[0].Start != 64*512 {
		t.Fatalf("%v, %+v", err, m)
	}
	if m.Find(TypePartitionMap) != nil {
		t.Error("Find found a partition map entry")
	}
}

func TestData(t *testing.T) {
	const size = 1 << 20
	d := synth(size, 512, 512, 512, [][2]uint32{{1, 63}, {64, 10}}, []string{TypePartitionMap, TypeHFS})
	e := d[1024:]
	for _, tt := range []struct {
		name               string
		dataStart, dataCnt uint32
		start, n           int64
	}{
		{"inner data area", 2, 4, 66 * 512, 4 * 512},
		{"no data count", 2, 0, 64 * 512, 10 * 512},
		{"data area past the partition", 8, 4, 64 * 512, 10 * 512},
	} {
		binary.BigEndian.PutUint32(e[80:], tt.dataStart)
		binary.BigEndian.PutUint32(e[84:], tt.dataCnt)
		copy(d[tt.start:], tt.name)
		m, err := Read(bytes.NewReader(d), size)
		if err != nil {
			t.Fatal(err)
		}
		r := m.Partitions[1].Data(m)
		b := make([]byte, len(tt.name))
		if _, err := r.ReadAt(b, 0); err != nil || string(b) != tt.name || r.Size() != tt.n {
			t.Errorf("%s: %q, %d bytes, %v", tt.name, b, r.Size(), err)
		}
	}
}
