package lzfse

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
)

// TestV1LiteralState gives a "bvx1" header a literal state of 1024, which the 10-bit field of a
// "bvx2" header cannot hold but v1's 16-bit one can.
func TestV1LiteralState(t *testing.T) {
	b := v2ToV1(t, readVector(t, "text-70k"))
	binary.LittleEndian.PutUint16(b[32:], litStates)
	if _, err := Decode(make([]byte, 70000), b); !errors.Is(err, ErrCorrupt) {
		t.Errorf("err = %v, want ErrCorrupt", err)
	}
}

// v1Block builds a "bvx1" block whose payloads are 8 zero bytes each. Its tables give one
// literal, 'a', and one D value, 1, a single state each, so every literal costs 10 bits and every
// L/M/D triple (0, 0, 1) 8 bits: decoding counts more symbols than the block holds bits for must
// run out of input.
func v1Block(nRaw, nLiterals, nMatches uint32) []byte {
	b := make([]byte, headerV1Size+16)
	le := binary.LittleEndian
	le.PutUint32(b, magicV1)
	le.PutUint32(b[4:], nRaw)
	le.PutUint32(b[8:], 16)
	le.PutUint32(b[12:], nLiterals)
	le.PutUint32(b[16:], nMatches)
	le.PutUint32(b[20:], 8)
	le.PutUint32(b[24:], 8)
	le.PutUint16(b[50+2*(lFreqOff+0):], lStates)
	le.PutUint16(b[50+2*(mFreqOff+0):], mStates)
	le.PutUint16(b[50+2*(dFreqOff+1):], 1)
	le.PutUint16(b[50+2*(litFreqOff+'a'):], 1)
	return b
}

// TestBitstreamExhausted declares more literals, then more L/M/D triples, than a block's bits can
// encode; the reader reaches the start of the block.
func TestBitstreamExhausted(t *testing.T) {
	stored := []byte{0, 0, 0, 0, 1, 0, 0, 0, 'a'} // one byte, so that a distance of 1 is valid
	binary.LittleEndian.PutUint32(stored, magicUncompressed)
	eos := binary.LittleEndian.AppendUint32(nil, magicEOS)
	for _, tt := range []struct {
		name string
		blk  []byte
	}{
		{"literals", v1Block(literalsPerBlock, literalsPerBlock, 0)},
		{"matches", v1Block(matchesPerBlock, 0, matchesPerBlock)},
	} {
		src := bytes.Join([][]byte{stored, tt.blk, eos}, nil)
		if _, err := Decode(make([]byte, 1+literalsPerBlock), src); !errors.Is(err, ErrCorrupt) || !errors.Is(err, errBitstream) {
			t.Errorf("%s: err = %v, want %v", tt.name, err, errBitstream)
		}
	}
}

// TestBitReaderPullClamp pulls more bits than the reader holds. The decoder never does (a refill
// guarantees 56 bits, and a step pulls at most 54); the clamp keeps a logic error from becoming
// a negative shift.
func TestBitReaderPullClamp(t *testing.T) {
	var r bitReader
	if !r.init([]byte{1, 2, 3, 4, 5, 6, 7}, 0) {
		t.Fatal("init failed")
	}
	if got := r.pull(64); got != 0x07060504030201 || r.nbits != 0 || r.accum != 0 {
		t.Errorf("pull(64) = %#x, %d bits and %#x left", got, r.nbits, r.accum)
	}
}
