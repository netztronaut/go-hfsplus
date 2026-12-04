package hfsplus

import (
	"errors"
	"testing"
	"time"
)

// TestVolRecordAccessors reads the Finder information, BSD flags and dates of records as Lstat
// returns them.
func TestVolRecordAccessors(t *testing.T) {
	v := openImage(t, "hfsplus-apm", Options{})
	rec := func(v *Volume, name string) *Record {
		t.Helper()
		fi, err := v.Lstat(name)
		if err != nil {
			t.Fatal(err)
		}
		return fi.Sys().(*Record)
	}

	r := rec(v, "xattr/typed.txt")
	if r.Type() != fourCC("TEXT") || r.Creator() != fourCC("ttxt") || r.FinderFlags() != 0 {
		t.Errorf("typed.txt: type %#x, creator %#x, Finder flags %#x", r.Type(), r.Creator(), r.FinderFlags())
	}
	if r.BSD.Flags() != 0 {
		t.Errorf("typed.txt: st_flags %#x", r.BSD.Flags())
	}
	if r := rec(v, "compressed/medium.txt"); r.BSD.Flags()&flagUFCompressed == 0 {
		t.Errorf("compressed/medium.txt: st_flags %#x", r.BSD.Flags())
	}
	if r := rec(v, "xattr"); !r.IsFolder || r.Type() != 0 || r.Creator() != 0 {
		t.Errorf("xattr: folder %v, type %#x, creator %#x", r.IsFolder, r.Type(), r.Creator())
	}

	// A date of 0 is 1904 as stored and 1970 as stat(2) presents it.
	r = rec(v, "xattr/typed.txt")
	r.BackupDate = 0
	raw := rec(openImage(t, "hfsplus-apm", Options{RawDates: true}), "xattr/typed.txt")
	raw.BackupDate = 0
	if !r.Backup().Equal(time.Unix(0, 0)) || raw.Backup().Year() != 1904 {
		t.Errorf("backup date 0: %v, raw %v", r.Backup(), raw.Backup())
	}
	for _, d := range []struct {
		name     string
		got, raw time.Time
		stored   uint32
	}{
		{"created", r.Created(), raw.Created(), r.CreateDate},
		{"modified", r.Modified(), raw.Modified(), r.ContentModDate},
		{"changed", r.Changed(), raw.Changed(), r.AttributeModDate},
		{"accessed", r.Accessed(), raw.Accessed(), r.AccessDate},
	} {
		if want := HFSTime(d.stored); !d.got.Equal(want) || !d.raw.Equal(want) || d.got.Year() < 2000 {
			t.Errorf("%s: %v, raw %v, stored %d", d.name, d.got, d.raw, d.stored)
		}
	}
	if h := v.Header(); h.Raw() != h.raw || string(h.raw[:2]) != "H+" {
		t.Errorf("Raw: %x", h.raw[:4])
	}
}

func TestVolDecodeRecord(t *testing.T) {
	folder := make([]byte, folderRecordSize)
	folder[1] = recFolder
	file := make([]byte, fileRecordSize)
	file[1] = recFile
	thread := make([]byte, 20)
	thread[1] = recFolderThread
	for _, tc := range []struct {
		name   string
		b      []byte
		ok     bool
		folder bool
		err    error
	}{
		{"empty", nil, false, false, errShortRecord},
		{"one-byte", []byte{0}, false, false, errShortRecord},
		{"short-folder", folder[:folderRecordSize-1], false, false, errShortRecord},
		{"short-file", file[:fileRecordSize-1], false, false, errShortRecord},
		{"folder", folder, true, true, nil},
		{"file", file, true, false, nil},
		{"thread", thread, false, false, nil},
	} {
		r, ok, err := decodeRecord(tc.b)
		if ok != tc.ok || !errors.Is(err, tc.err) || (r != nil) != ok || ok && r.IsFolder != tc.folder {
			t.Errorf("%s: %+v, %v, %v", tc.name, r, ok, err)
		}
	}
}
