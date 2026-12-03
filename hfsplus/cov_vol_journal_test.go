package hfsplus

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
)

// volJournal writes a journal of its own into a copy of the clean jhfsplus-apm partition, laid
// out as xnu's vfs_journal.c writes one: the journal header, then block list headers, each followed
// by the blocks it lists, in a circular buffer that wraps from its end back to jhdr_size.
type volJournal struct {
	t     testing.TB
	part  []byte
	size  int64 // the partition's
	jib   int64 // partition offset of the journal info block
	off   int64 // partition offset of the journal
	jsize int64
	jhdr  int64 // jhdr_size
	blhdr int64 // blhdr_size
	order binary.ByteOrder

	start, end int64
}

// volJBlock is one journaled block: bnum in units of jhdr_size, or ^0 for a killed block.
type volJBlock struct {
	bnum uint64
	data []byte
}

const volChecked = blhdrCheckChecksums | blhdrFirstHeader

func volNewJournal(t testing.TB, order binary.ByteOrder) *volJournal {
	t.Helper()
	disk := loadImage(t, "jhfsplus-apm")
	off, size := partitionOf(t, disk)
	part := bytes.Clone(disk[off : off+size])
	h := decodeVolumeHeader(part[headerOffset:])
	jib := int64(h.JournalInfoBlock) * int64(h.BlockSize)
	j := &volJournal{
		t: t, part: part, size: size, jib: jib,
		off: int64(be64(part[jib+36:])), jsize: int64(be64(part[jib+44:])),
		jhdr: 512, blhdr: 8192, order: order,
	}
	clear(part[j.off : j.off+j.jsize])
	j.start, j.end = j.jhdr, j.jhdr
	j.header(nil)
	return j
}

// put writes b at journal offset pos, wrapping as the journal does.
func (j *volJournal) put(pos int64, b []byte) {
	for len(b) > 0 {
		if pos >= j.jsize {
			pos = j.jhdr + (pos-j.jsize)%(j.jsize-j.jhdr)
		}
		n := copy(j.part[j.off+pos:j.off+j.jsize], b)
		b = b[n:]
		pos += int64(n)
	}
}

// raw returns the journal from offset pos on, for edits that do not wrap.
func (j *volJournal) raw(pos int64) []byte { return j.part[j.off+pos : j.off+j.jsize] }

// header writes the journal header from start and end; edit, when not nil, changes it before its
// checksum is computed.
func (j *volJournal) header(edit func(h []byte)) {
	o := j.order
	h := make([]byte, j.jhdr)
	o.PutUint32(h[0:], journalMagic)
	o.PutUint32(h[4:], journalEndian)
	o.PutUint64(h[8:], uint64(j.start))
	o.PutUint64(h[16:], uint64(j.end))
	o.PutUint64(h[24:], uint64(j.jsize))
	o.PutUint32(h[32:], uint32(j.blhdr))
	o.PutUint32(h[40:], uint32(j.jhdr))
	o.PutUint32(h[44:], 7)
	if edit != nil {
		edit(h)
	}
	o.PutUint32(h[36:], journalChecksum(h[:journalHeaderChecksumSize]))
	j.put(0, h)
}

// txn writes a transaction at pos and returns the offset that follows it. edit, when not nil,
// changes the block list header before its checksum is computed.
func (j *volJournal) txn(pos int64, seq, flags uint32, edit func(b []byte), blocks ...volJBlock) int64 {
	o := j.order
	b := make([]byte, j.blhdr)
	used := j.blhdr
	data := pos + j.blhdr
	for i, blk := range blocks {
		bi := b[blockInfoSize*(i+2):]
		o.PutUint64(bi[0:], blk.bnum)
		o.PutUint32(bi[8:], uint32(len(blk.data)))
		o.PutUint32(bi[12:], journalChecksum(blk.data))
		j.put(data, blk.data)
		data += int64(len(blk.data))
		used += int64(len(blk.data))
	}
	o.PutUint16(b[0:], uint16(j.blhdr/blockInfoSize-1))
	o.PutUint16(b[2:], uint16(len(blocks)+1))
	o.PutUint32(b[4:], uint32(used))
	o.PutUint32(b[12:], flags)
	o.PutUint32(b[28:], seq)
	if edit != nil {
		edit(b)
	}
	clear(b[8:12])
	o.PutUint32(b[8:], journalChecksum(b[:blhdrChecksumSize]))
	j.put(pos, b)
	return j.wrapped(pos + used)
}

func (j *volJournal) wrapped(pos int64) int64 {
	if pos >= j.jsize {
		pos = j.jhdr + (pos-j.jsize)%(j.jsize-j.jhdr)
	}
	return pos
}

// vh returns block 2 of the partition, the volume header, with its write count set to n.
func (j *volJournal) vh(n uint32) volJBlock {
	b := bytes.Clone(j.part[headerOffset : headerOffset+512])
	binary.BigEndian.PutUint32(b[68:], n)
	return volJBlock{bnum: headerOffset / 512, data: b}
}

func volKilled(n int) volJBlock { return volJBlock{bnum: ^uint64(0), data: make([]byte, n)} }

func (j *volJournal) open(opts Options) (*Volume, error) {
	return Open(bytes.NewReader(j.part), j.size, opts)
}

// TestVolJournalReplay replays a transaction that rewrites the volume header, written in either
// byte order, and once where the transaction wraps around the end of the buffer.
func TestVolJournalReplay(t *testing.T) {
	for _, tc := range []struct {
		name  string
		order binary.ByteOrder
		start int64
	}{
		{"intel", binary.LittleEndian, 512},
		{"powerpc", binary.BigEndian, 512},
		{"wrapped", binary.LittleEndian, 524288 - 4096},
		{"wrapped-data", binary.BigEndian, 524288 - 8192},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := volNewJournal(t, tc.order)
			orig := decodeVolumeHeader(j.part[headerOffset:]).WriteCount
			j.start = tc.start
			j.end = j.txn(j.start, 3, volChecked, nil, j.vh(0xC0FFEE), volKilled(1024))
			j.header(nil)

			v, err := j.open(Options{})
			if err != nil {
				t.Fatal(err)
			}
			info := v.Journal()
			if !info.Pending || !info.Replayed || info.BigEndian != (tc.order == binary.BigEndian) ||
				info.Transactions != 1 || info.Blocks != 2 || info.BlocksKilled != 1 || info.PastEnd != 0 {
				t.Errorf("journal %+v", info)
			}
			if got := v.Header().WriteCount; got != 0xC0FFEE {
				t.Errorf("replayed write count %#x", got)
			}
			if got, want := listing(t, v), golden(t, "jhfsplus-apm"); got != want {
				t.Errorf("listing after replay differs:\n%s", diffLines(want, got))
			}

			od, err := j.open(Options{Journal: OnDisk})
			if err != nil {
				t.Fatal(err)
			}
			if info := od.Journal(); !info.Pending || info.Replayed || od.Header().WriteCount != orig {
				t.Errorf("on disk: %+v, write count %#x", info, od.Header().WriteCount)
			}
			if _, err := j.open(Options{Journal: Refuse}); !errors.Is(err, ErrJournalNotReplayed) {
				t.Errorf("Refuse: %v", err)
			}
		})
	}
}

// TestVolJournalKilledOnly replays a transaction whose blocks were all cancelled: it is pending,
// but there is nothing to overlay.
func TestVolJournalKilledOnly(t *testing.T) {
	j := volNewJournal(t, binary.LittleEndian)
	j.end = j.txn(j.start, 1, volChecked, nil, volKilled(512), volKilled(512))
	j.header(nil)
	v, err := j.open(Options{})
	if err != nil {
		t.Fatal(err)
	}
	if info := v.Journal(); !info.Pending || info.Replayed || info.BlocksKilled != 2 || v.dev.overlay != nil {
		t.Errorf("journal %+v", info)
	}
}

// TestVolJournalPastEnd writes a second transaction after end, as a crash between writing a
// transaction and updating the journal header leaves it: xnu replays it when it continues the
// sequence and its checksums hold, and so does Open.
func TestVolJournalPastEnd(t *testing.T) {
	const full = 524288 - 512
	for _, tc := range []struct {
		name     string
		seq      uint32
		edit     func(o binary.ByteOrder) func(b []byte)
		blocks   func(j *volJournal) []volJBlock
		pastEnd  int
		wantSeen uint32 // the write count the replayed header has
	}{
		{"continues", 101, nil, func(j *volJournal) []volJBlock { return []volJBlock{j.vh(2)} }, 1, 2},
		{"same-seq", 100, nil, func(j *volJournal) []volJBlock { return []volJBlock{j.vh(2)} }, 1, 2},
		{"older", 50, nil, func(j *volJournal) []volJBlock { return []volJBlock{j.vh(2)} }, 0, 1},
		{"bad-block", 101, func(o binary.ByteOrder) func(b []byte) {
			return func(b []byte) { o.PutUint32(b[2*blockInfoSize+12:], 0xBAD) }
		}, func(j *volJournal) []volJBlock { return []volJBlock{j.vh(2)} }, 0, 1},
		{"unchecked", 101, func(o binary.ByteOrder) func(b []byte) {
			return func(b []byte) { o.PutUint32(b[12:], 0) }
		}, func(j *volJournal) []volJBlock { return []volJBlock{j.vh(2)} }, 0, 1},
		// The second transaction takes the rest of the buffer: the scan stops having gone round.
		{"fills", 101, nil, func(j *volJournal) []volJBlock {
			return []volJBlock{j.vh(2), volKilled(full - 8192 - 512 - 8192 - 512)}
		}, 1, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := volNewJournal(t, binary.LittleEndian)
			j.end = j.txn(j.start, 100, volChecked, nil, j.vh(1))
			var edit func(b []byte)
			if tc.edit != nil {
				edit = tc.edit(j.order)
			}
			j.txn(j.end, tc.seq, volChecked, edit, tc.blocks(j)...)
			j.header(nil)
			v, err := j.open(Options{})
			if err != nil {
				t.Fatal(err)
			}
			info := v.Journal()
			if info.PastEnd != tc.pastEnd || info.Transactions != 1+tc.pastEnd {
				t.Errorf("journal %+v", info)
			}
			if got := v.Header().WriteCount; got != tc.wantSeen {
				t.Errorf("write count %d, want %d", got, tc.wantSeen)
			}
		})
	}
}

// TestVolJournalNeverReachesEnd has a transaction that goes all the way round the buffer without
// meeting end, which is not on a transaction boundary.
func TestVolJournalNeverReachesEnd(t *testing.T) {
	j := volNewJournal(t, binary.LittleEndian)
	j.txn(j.start, 1, volChecked, nil, volKilled(524288-512-8192))
	j.end = j.start + 8192
	j.header(nil)
	if _, err := j.open(Options{}); !errors.Is(err, ErrCorrupt) {
		t.Errorf("Open: %v", err)
	}
}

// TestVolJournalSequence has a transaction older than the one before it, before end.
func TestVolJournalSequence(t *testing.T) {
	j := volNewJournal(t, binary.LittleEndian)
	next := j.txn(j.start, 10, volChecked, nil, j.vh(1))
	j.end = j.txn(next, 5, volChecked, nil, j.vh(2))
	j.header(nil)
	if _, err := j.open(Options{}); !errors.Is(err, ErrCorrupt) {
		t.Errorf("Open: %v", err)
	}
}

// TestVolJournalBadTransaction damages the one transaction before end in each way the block list
// header is checked: Open fails, or, with OnDisk, reports the error and reads the disk as it is.
func TestVolJournalBadTransaction(t *testing.T) {
	o := binary.LittleEndian
	for _, tc := range []struct {
		name   string
		flags  uint32
		edit   func(b []byte)
		blocks func(j *volJournal) []volJBlock
		after  func(j *volJournal) // edits the journal after it is written
	}{
		{name: "header-checksum", after: func(j *volJournal) { j.raw(j.start)[8] ^= 1 }},
		{name: "no-blocks", edit: func(b []byte) { o.PutUint16(b[2:], 0) }},
		{name: "too-many-blocks", edit: func(b []byte) { o.PutUint16(b[2:], 600) }},
		{name: "over-max-blocks", edit: func(b []byte) { o.PutUint16(b[0:], 1) }},
		{name: "bytes-used-small", edit: func(b []byte) { o.PutUint32(b[4:], 512) }},
		{name: "bytes-used-large", edit: func(b []byte) { o.PutUint32(b[4:], 1<<30) }},
		{name: "empty-block", edit: func(b []byte) { o.PutUint32(b[2*blockInfoSize+8:], 0) }},
		{name: "huge-block", edit: func(b []byte) { o.PutUint32(b[2*blockInfoSize+8:], 2<<20) }},
		{name: "sizes-disagree", edit: func(b []byte) { o.PutUint32(b[4:], 8192+1024) }},
		{name: "block-checksum", edit: func(b []byte) { o.PutUint32(b[2*blockInfoSize+12:], 0xBAD) }},
		{name: "past-partition", blocks: func(j *volJournal) []volJBlock {
			return []volJBlock{{bnum: uint64(j.size / 512), data: make([]byte, 512)}}
		}},
		{name: "straddles-end", blocks: func(j *volJournal) []volJBlock {
			return []volJBlock{{bnum: uint64(j.size/512 - 1), data: make([]byte, 1024)}}
		}},
		{name: "partial-block", blocks: func(j *volJournal) []volJBlock {
			return []volJBlock{{bnum: 2, data: make([]byte, 1000)}}
		}},
		{name: "unchecked-bytes-used", flags: blhdrFirstHeader, edit: func(b []byte) { o.PutUint32(b[4:], 0) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := volNewJournal(t, o)
			blocks := []volJBlock{j.vh(1)}
			if tc.blocks != nil {
				blocks = tc.blocks(j)
			}
			flags := uint32(volChecked)
			if tc.flags != 0 {
				flags = tc.flags
			}
			j.end = j.txn(j.start, 1, flags, tc.edit, blocks...)
			j.header(nil)
			if tc.after != nil {
				tc.after(j)
			}
			if _, err := j.open(Options{}); !errors.Is(err, ErrCorrupt) {
				t.Errorf("Replay: %v", err)
			}
			if _, err := j.open(Options{Journal: Refuse}); !errors.Is(err, ErrCorrupt) {
				t.Errorf("Refuse: %v", err)
			}
			v, err := j.open(Options{Journal: OnDisk})
			if err != nil {
				t.Fatalf("OnDisk: %v", err)
			}
			if info := v.Journal(); !errors.Is(info.Err, ErrCorrupt) || !info.Journaled || info.Replayed {
				t.Errorf("OnDisk journal %+v", info)
			}
		})
	}
}

// TestVolJournalHeader damages the journal header in each way it is checked.
func TestVolJournalHeader(t *testing.T) {
	for _, tc := range []struct {
		name  string
		order binary.ByteOrder
		edit  func(o binary.ByteOrder, h []byte)
		after func(j *volJournal)
	}{
		{name: "magic", edit: func(o binary.ByteOrder, h []byte) { o.PutUint32(h[0:], 0x12345678) }},
		{name: "endian-le", edit: func(o binary.ByteOrder, h []byte) { o.PutUint32(h[4:], 0x87654321) }},
		{name: "endian-be", order: binary.BigEndian, edit: func(o binary.ByteOrder, h []byte) { o.PutUint32(h[4:], 1) }},
		{name: "checksum", after: func(j *volJournal) { j.raw(0)[36] ^= 1 }},
		{name: "jhdr-small", edit: func(o binary.ByteOrder, h []byte) { o.PutUint32(h[40:], 256) }},
		{name: "jhdr-large", edit: func(o binary.ByteOrder, h []byte) { o.PutUint32(h[40:], 2<<20) }},
		{name: "jhdr-odd", edit: func(o binary.ByteOrder, h []byte) { o.PutUint32(h[40:], 1536) }},
		{name: "size", edit: func(o binary.ByteOrder, h []byte) { o.PutUint64(h[24:], 1<<20) }},
		{name: "blhdr-small", edit: func(o binary.ByteOrder, h []byte) { o.PutUint32(h[32:], 16) }},
		{name: "blhdr-large", edit: func(o binary.ByteOrder, h []byte) { o.PutUint32(h[32:], 524288) }},
		{name: "blhdr-odd", edit: func(o binary.ByteOrder, h []byte) { o.PutUint32(h[32:], 8000) }},
		{name: "start-zero", edit: func(o binary.ByteOrder, h []byte) { o.PutUint64(h[8:], 0) }},
		{name: "start-past", edit: func(o binary.ByteOrder, h []byte) { o.PutUint64(h[8:], 524288) }},
		{name: "end-zero", edit: func(o binary.ByteOrder, h []byte) { o.PutUint64(h[16:], 100) }},
		{name: "end-past", edit: func(o binary.ByteOrder, h []byte) { o.PutUint64(h[16:], 1<<40) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := tc.order
			if o == nil {
				o = binary.LittleEndian
			}
			j := volNewJournal(t, o)
			if tc.edit != nil {
				j.header(func(h []byte) { tc.edit(o, h) })
			}
			if tc.after != nil {
				tc.after(j)
			}
			if _, err := j.open(Options{}); !errors.Is(err, ErrCorrupt) {
				t.Errorf("Replay: %v", err)
			}
			v, err := j.open(Options{Journal: OnDisk})
			if err != nil {
				t.Fatalf("OnDisk: %v", err)
			}
			if info := v.Journal(); !errors.Is(info.Err, ErrCorrupt) || !info.CleanlyUnmounted || info.HeaderValid {
				t.Errorf("OnDisk journal %+v", info)
			}
			if got, want := listing(t, v), golden(t, "jhfsplus-apm"); got != want {
				t.Errorf("listing differs:\n%s", diffLines(want, got))
			}
		})
	}
}

// TestVolJournalInfoBlock covers the journal info block's flags and its location of the journal.
func TestVolJournalInfoBlock(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flags uint32
		off   int64 // 0 keeps the journal's
		size  int64
		check func(t *testing.T, info JournalInfo)
	}{
		{name: "external", flags: jibInFS | jibOtherDev, check: func(t *testing.T, info JournalInfo) {
			if !info.External || info.HeaderValid || info.Pending {
				t.Errorf("journal %+v", info)
			}
		}},
		{name: "not-in-fs", flags: 0, check: func(t *testing.T, info JournalInfo) {
			if info.InFilesystem || info.HeaderValid {
				t.Errorf("journal %+v", info)
			}
		}},
		{name: "needs-init", flags: jibInFS | jibNeedInit, check: func(t *testing.T, info JournalInfo) {
			if !info.NeedsInit || info.HeaderValid || info.Pending || info.Size != 524288 {
				t.Errorf("journal %+v", info)
			}
		}},
		{name: "offset", flags: jibInFS, off: 1 << 40},
		{name: "negative", flags: jibInFS, off: -4096},
		{name: "small", flags: jibInFS, size: 512},
		{name: "long", flags: jibInFS, size: 1 << 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := volNewJournal(t, binary.LittleEndian)
			// A garbage header: only a journal that is read notices it.
			clear(j.raw(0)[:512])
			jib := j.part[j.jib:]
			binary.BigEndian.PutUint32(jib[0:], tc.flags)
			if tc.off != 0 {
				binary.BigEndian.PutUint64(jib[36:], uint64(tc.off))
			}
			if tc.size != 0 {
				binary.BigEndian.PutUint64(jib[44:], uint64(tc.size))
			}
			v, err := j.open(Options{})
			if tc.check == nil {
				if !errors.Is(err, ErrCorrupt) {
					t.Errorf("Open: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			tc.check(t, v.Journal())
		})
	}
}

// TestVolJournalReplayedBadHeader journals a volume header that is not one: the header Open
// reads after the replay is checked like the one before it.
func TestVolJournalReplayedBadHeader(t *testing.T) {
	j := volNewJournal(t, binary.LittleEndian)
	bad := j.vh(1)
	copy(bad.data, "XX")
	j.end = j.txn(j.start, 1, volChecked, nil, bad)
	j.header(nil)
	if _, err := j.open(Options{}); !errors.Is(err, ErrNotHFSPlus) {
		t.Errorf("Open: %v", err)
	}
	if _, err := j.open(Options{Journal: OnDisk}); err != nil {
		t.Errorf("OnDisk: %v", err)
	}
}

// TestVolJournalMaxBlocks replays the dirty fixture's journal with a cap below its size.
func TestVolJournalMaxBlocks(t *testing.T) {
	disk := loadImage(t, "dirty-jhfsplus-apm")
	off, size := partitionOf(t, disk)
	part := bytes.NewReader(disk[off : off+size])
	if _, err := Open(part, size, Options{MaxJournalBlocks: 1}); !errors.Is(err, ErrUnsupported) {
		t.Errorf("MaxJournalBlocks 1: %v", err)
	}
	// Counting does not record, so the cap does not apply.
	if _, err := Open(part, size, Options{MaxJournalBlocks: 1, Journal: OnDisk}); err != nil {
		t.Errorf("OnDisk: %v", err)
	}
	if _, err := Open(part, size, Options{MaxJournalBlocks: 1 << 20}); err != nil {
		t.Errorf("MaxJournalBlocks 1<<20: %v", err)
	}
}
