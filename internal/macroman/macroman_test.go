package macroman

import (
	"testing"
	"unicode/utf8"
)

func TestDecode(t *testing.T) {
	for _, tt := range []struct {
		in   string
		want string
	}{
		{"", ""},
		{"Apple", "Apple"},
		{"Apple\x00HFS", "Apple"}, // stops at the first NUL
		{"\x00Apple", ""},         // an empty name padded with NULs
		{"Caf\x8e", "Café"},       // é
		{"\x80\x9f\xa5\xdb\xf0\xff", "Äü•€ˇ"}, // the table's ends, the bullet, the euro, the Apple logo
		{"Mac\xcaOS", "Mac OS"},                // 0xCA is a no-break space
	} {
		if got := Decode([]byte(tt.in)); got != tt.want {
			t.Errorf("Decode(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// TestHighHalf checks that every byte 0x80-0xFF decodes to one rune outside ASCII and that no
// two bytes decode to the same one: Mac OS Roman is a bijection.
func TestHighHalf(t *testing.T) {
	seen := map[rune]byte{}
	for c := 0x80; c <= 0xFF; c++ {
		s := Decode([]byte{byte(c)})
		r, n := utf8.DecodeRuneInString(s)
		if n != len(s) || r < 0x80 || r == utf8.RuneError {
			t.Errorf("%#x decodes to %q", c, s)
			continue
		}
		if prev, ok := seen[r]; ok {
			t.Errorf("%#x and %#x both decode to %q", prev, c, r)
		}
		seen[r] = byte(c)
	}
}
