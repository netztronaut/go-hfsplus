package hfsplus

import (
	"errors"
	"strings"
	"testing"
)

func TestAPIXattrAbsent(t *testing.T) {
	v := openImage(t, "hfsplus-apm", Options{})
	for _, tc := range []struct{ name, attr string }{
		{"a/b/file.txt", XattrFinderInfo},                          // all zero
		{"a/b/file.txt", XattrResourceFork},                        // empty
		{"a", XattrResourceFork},                                   // a folder
		{"compressed/made/type4-zlib-rsrc.txt", XattrResourceFork}, // the compressed data
		{"compressed/made/type3-zlib-attr.txt", XattrDecmpfs},      // hidden, as macOS hides it
		{"a/b/file.txt", XattrDecmpfs},                             // not compressed
		{"a/b/file.txt", strings.Repeat("x", 200)},                 // longer than a key holds
		{"a/b/file.txt", "\xff"},                                   // not UTF-8
	} {
		if _, err := v.GetXattr(tc.name, tc.attr); !errors.Is(err, ErrNoXattr) {
			t.Errorf("GetXattr(%s, %q): %v", tc.name, tc.attr, err)
		}
	}
}
