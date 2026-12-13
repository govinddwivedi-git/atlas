package codec

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"math/rand"
	"reflect"
	"testing"
)

// ---- uvarint -------------------------------------------------------------

func TestUvarintKnownEncodings(t *testing.T) {
	cases := []struct {
		v    uint64
		want []byte
	}{
		{0, []byte{0x00}},
		{1, []byte{0x01}},
		{127, []byte{0x7f}},
		{128, []byte{0x80, 0x01}},
		{300, []byte{0xac, 0x02}}, // 300 = 0b10_0101100 -> 0101100|1, 10 -> 0xac 0x02
		{16383, []byte{0xff, 0x7f}},
		{16384, []byte{0x80, 0x80, 0x01}},
		{math.MaxUint32, []byte{0xff, 0xff, 0xff, 0xff, 0x0f}},
		{math.MaxUint64, []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01}},
	}
	for _, c := range cases {
		if got := AppendUvarint(nil, c.v); !bytes.Equal(got, c.want) {
			t.Errorf("AppendUvarint(%d) = % x, want % x", c.v, got, c.want)
		}
		v, n, err := Uvarint(c.want)
		if err != nil || v != c.v || n != len(c.want) {
			t.Errorf("Uvarint(% x) = %d, %d, %v; want %d, %d", c.want, v, n, err, c.v, len(c.want))
		}
	}
}

func TestUvarintRoundTripRandom(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 20000; i++ {
		v := rng.Uint64() >> uint(rng.Intn(64)) // spread over all lengths
		enc := AppendUvarint(nil, v)
		got, n, err := Uvarint(append(enc, 0xAA, 0xBB)) // trailing bytes must be left alone
		if err != nil || got != v || n != len(enc) {
			t.Fatalf("v=%d: got %d n=%d err=%v, encoding % x", v, got, n, err, enc)
		}
	}
}

func TestUvarintRejectsBadInput(t *testing.T) {
	cases := []struct {
		name string
		in   []byte
		want error
	}{
		{"empty", nil, ErrTruncated},
		{"continuation without end", []byte{0x80}, ErrTruncated},
		{"nine continuation bytes", bytes.Repeat([]byte{0xff}, 9), ErrTruncated},
		{"ten continuation bytes", bytes.Repeat([]byte{0xff}, 10), ErrOverflow},
		{"eleven bytes", append(bytes.Repeat([]byte{0xff}, 10), 0x01), ErrOverflow},
		{"10th byte too large", append(bytes.Repeat([]byte{0xff}, 9), 0x02), ErrOverflow},
		{"zero encoded in two bytes", []byte{0x80, 0x00}, ErrNonCanonical},
		{"one encoded in three bytes", []byte{0x81, 0x80, 0x00}, ErrNonCanonical},
	}
	for _, c := range cases {
		if _, _, err := Uvarint(c.in); !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v, want %v", c.name, err, c.want)
		}
	}
	// Every proper prefix of a valid encoding is truncated, never a wrong value.
	enc := AppendUvarint(nil, math.MaxUint64)
	for i := 0; i < len(enc); i++ {
		if _, _, err := Uvarint(enc[:i]); err == nil {
			t.Errorf("prefix of length %d decoded without error", i)
		}
	}
}

// Whatever decodes must re-encode to exactly the bytes consumed (one valid
// encoding per value), and decoding must never read past its input.
func FuzzUvarint(f *testing.F) {
	for _, s := range [][]byte{{0}, {0x80, 0x01}, {0xff, 0xff, 0xff, 0xff, 0x0f}, {0x80, 0x00}, bytes.Repeat([]byte{0xff}, 11)} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		v, n, err := Uvarint(b)
		if err != nil {
			return
		}
		if n < 1 || n > len(b) {
			t.Fatalf("consumed %d of %d bytes", n, len(b))
		}
		if re := AppendUvarint(nil, v); !bytes.Equal(re, b[:n]) {
			t.Fatalf("decode %x -> %d -> encode %x", b[:n], v, re)
		}
	})
}

// ---- blocks --------------------------------------------------------------

func randomBlock(rng *rand.Rand, n int, prev int64, maxGap uint32) (docs, tfs []uint32) {
	cur := prev
	for i := 0; i < n; i++ {
		gap := int64(1 + rng.Uint32()%maxGap)
		if cur+gap > math.MaxUint32 {
			break
		}
		cur += gap
		docs = append(docs, uint32(cur))
		tfs = append(tfs, 1+rng.Uint32()%1000)
	}
	return
}

func TestBlockRoundTrip(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	for n := 1; n <= BlockSize; n++ {
		for _, prev := range []int64{-1, 0, 12345} {
			docs, tfs := randomBlock(rng, n, prev, 1000)
			enc, err := AppendBlock(nil, prev, docs, tfs)
			if err != nil {
				t.Fatal(err)
			}
			gd, gt := make([]uint32, len(docs)), make([]uint32, len(docs))
			used, err := DecodeBlock(append(enc, 0xEE), prev, gd, gt) // trailing byte untouched
			if err != nil || used != len(enc) {
				t.Fatalf("n=%d prev=%d: used=%d/%d err=%v", n, prev, used, len(enc), err)
			}
			if !reflect.DeepEqual(gd, docs) || !reflect.DeepEqual(gt, tfs) {
				t.Fatalf("n=%d prev=%d: round trip mismatch", n, prev)
			}
		}
	}
}

func TestBlockExtremes(t *testing.T) {
	// First doc 0 right after prev=-1 (gap 1), and the largest doc ID.
	docs := []uint32{0, 1, math.MaxUint32 - 1, math.MaxUint32}
	tfs := []uint32{1, math.MaxUint32, 7, 1}
	enc, err := AppendBlock(nil, -1, docs, tfs)
	if err != nil {
		t.Fatal(err)
	}
	gd, gt := make([]uint32, 4), make([]uint32, 4)
	if _, err := DecodeBlock(enc, -1, gd, gt); err != nil || !reflect.DeepEqual(gd, docs) || !reflect.DeepEqual(gt, tfs) {
		t.Fatalf("got %v %v err=%v", gd, gt, err)
	}
}

func TestBlockEncodeValidation(t *testing.T) {
	bad := []struct {
		name      string
		prev      int64
		docs, tfs []uint32
	}{
		{"length mismatch", -1, []uint32{1, 2}, []uint32{1}},
		{"not increasing", -1, []uint32{5, 5}, []uint32{1, 1}},
		{"decreasing", -1, []uint32{5, 4}, []uint32{1, 1}},
		{"first doc not above prev", 7, []uint32{7}, []uint32{1}},
		{"zero tf", -1, []uint32{1}, []uint32{0}},
		{"too many postings", -1, make([]uint32, BlockSize+1), make([]uint32, BlockSize+1)},
	}
	for _, c := range bad {
		if _, err := AppendBlock(nil, c.prev, c.docs, c.tfs); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", c.name, err)
		}
	}
}

func TestBlockDecodeRejectsCorruption(t *testing.T) {
	docs, tfs := []uint32{3, 10, 11}, []uint32{2, 1, 5}
	enc, _ := AppendBlock(nil, -1, docs, tfs)
	gd, gt := make([]uint32, 3), make([]uint32, 3)
	for i := 0; i < len(enc); i++ { // every proper prefix is truncated
		if _, err := DecodeBlock(enc[:i], -1, gd, gt); err == nil {
			t.Errorf("prefix %d decoded without error", i)
		}
	}
	// Zero gap: second posting not above first.
	if _, err := DecodeBlock([]byte{4, 0, 1, 1, 1, 1}, -1, make([]uint32, 2), make([]uint32, 2)); !errors.Is(err, ErrInvalid) {
		t.Errorf("zero gap: %v", err)
	}
	// Zero tf.
	if _, err := DecodeBlock([]byte{1, 1, 0, 1}, -1, make([]uint32, 2), make([]uint32, 2)); !errors.Is(err, ErrInvalid) {
		t.Errorf("zero tf: %v", err)
	}
	// Doc ID beyond uint32: a gap of 2^32 after prev=-1.
	big := AppendUvarint(nil, 1<<32)
	big = append(big, 1)
	if _, err := DecodeBlock(big, -1, make([]uint32, 1), make([]uint32, 1)); !errors.Is(err, ErrOverflow) {
		t.Errorf("overflow: %v", err)
	}
}

// Any bytes that decode as a block must re-encode to exactly the bytes used.
func FuzzDecodeBlock(f *testing.F) {
	seed, _ := AppendBlock(nil, -1, []uint32{3, 10, 11}, []uint32{2, 1, 5})
	f.Add(seed, uint8(3), int64(-1))
	f.Add([]byte{}, uint8(0), int64(0))
	f.Add(bytes.Repeat([]byte{0xff}, 40), uint8(5), int64(100))
	f.Fuzz(func(t *testing.T, b []byte, n uint8, prev int64) {
		if int(n) > BlockSize || prev < -1 || prev > math.MaxUint32 {
			return
		}
		docs, tfs := make([]uint32, n), make([]uint32, n)
		used, err := DecodeBlock(b, prev, docs, tfs)
		if err != nil {
			return
		}
		if used > len(b) {
			t.Fatalf("used %d > len %d", used, len(b))
		}
		re, err := AppendBlock(nil, prev, docs, tfs)
		if err != nil || !bytes.Equal(re, b[:used]) {
			t.Fatalf("re-encode mismatch: err=%v\n in % x\nout % x", err, b[:used], re)
		}
	})
}

// ---- positions -----------------------------------------------------------

func TestPositionsRoundTrip(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	for trial := 0; trial < 500; trial++ {
		n := rng.Intn(300)
		pos := make([]uint32, n)
		var cur uint32
		for i := range pos {
			if i == 0 {
				cur = rng.Uint32() % 100000
			} else if rng.Intn(5) > 0 { // repeats (delta 0) are allowed
				cur += uint32(rng.Intn(50))
			}
			pos[i] = cur
		}
		enc, err := AppendPositions(nil, pos)
		if err != nil {
			t.Fatal(err)
		}
		got := make([]uint32, n)
		used, err := DecodePositions(append(enc, 9), got)
		if err != nil || used != len(enc) || !reflect.DeepEqual(got, pos) {
			t.Fatalf("trial %d: used=%d/%d err=%v", trial, used, len(enc), err)
		}
	}
	if _, err := AppendPositions(nil, []uint32{5, 4}); !errors.Is(err, ErrInvalid) {
		t.Errorf("decreasing positions accepted: %v", err)
	}
	if _, err := DecodePositions([]byte{1}, make([]uint32, 2)); !errors.Is(err, ErrTruncated) {
		t.Errorf("truncated positions: %v", err)
	}
	// Running sum beyond uint32.
	over := AppendUvarint(AppendUvarint(nil, math.MaxUint32), 1)
	if _, err := DecodePositions(over, make([]uint32, 2)); !errors.Is(err, ErrOverflow) {
		t.Errorf("position overflow: %v", err)
	}
}

func FuzzDecodePositions(f *testing.F) {
	seed, _ := AppendPositions(nil, []uint32{0, 3, 3, 90})
	f.Add(seed, uint8(4))
	f.Add([]byte{0xff, 0xff, 0xff, 0xff, 0x0f, 0x01}, uint8(2))
	f.Fuzz(func(t *testing.T, b []byte, n uint8) {
		dst := make([]uint32, n)
		used, err := DecodePositions(b, dst)
		if err != nil {
			return
		}
		re, err := AppendPositions(nil, dst)
		if err != nil || used > len(b) || !bytes.Equal(re, b[:used]) {
			t.Fatalf("re-encode mismatch: err=%v used=%d\n in % x\nout % x", err, used, b[:min(used, len(b))], re)
		}
	})
}

// ---- framing -------------------------------------------------------------

func TestFrameRoundTripAndStreamingWriter(t *testing.T) {
	payload := []byte("the quick brown fox")
	framed, err := Frame(KindPostings, payload)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Open(framed, KindPostings, true)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("Open = %q, %v", got, err)
	}

	// The streaming writer produces the same bytes and reports offsets.
	var buf bytes.Buffer
	fw, _ := NewWriter(&buf, KindPostings)
	fw.Write(payload[:5])
	if fw.Offset() != 5 {
		t.Fatalf("Offset = %d, want 5", fw.Offset())
	}
	fw.Write(payload[5:])
	if err := fw.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf.Bytes(), framed) {
		t.Fatal("streaming writer output differs from Frame")
	}
	if _, err := fw.Write([]byte("x")); !errors.Is(err, ErrClosed) {
		t.Errorf("write after close: %v", err)
	}

	// Empty payload is legal.
	empty, _ := Frame(KindMeta, nil)
	if p, err := Open(empty, KindMeta, true); err != nil || len(p) != 0 {
		t.Errorf("empty payload: %v %v", p, err)
	}
}

// CRC-32 detects every single-byte change and every burst of up to 32 bits, so
// flipping any one byte anywhere (header, payload or footer) must be caught.
func TestFrameDetectsEverySingleByteCorruption(t *testing.T) {
	framed, _ := Frame(KindDict, bytes.Repeat([]byte("atlas index payload "), 8))
	for i := range framed {
		for _, mask := range []byte{0x01, 0x80, 0xff} {
			bad := append([]byte(nil), framed...)
			bad[i] ^= mask
			if _, err := Open(bad, KindDict, true); err == nil {
				t.Fatalf("flip of byte %d (mask %#x) was not detected", i, mask)
			}
		}
	}
}

func TestFrameRejectsEveryTruncation(t *testing.T) {
	framed, _ := Frame(KindDict, []byte("0123456789"))
	for n := 0; n < len(framed); n++ {
		if _, err := Open(framed[:n], KindDict, true); err == nil {
			t.Fatalf("truncation to %d bytes was not detected", n)
		}
	}
}

func TestFrameDistinctErrors(t *testing.T) {
	framed, _ := Frame(KindDict, []byte("x"))
	mutate := func(f func(b []byte)) []byte {
		b := append([]byte(nil), framed...)
		f(b)
		return b
	}
	if _, err := Open(mutate(func(b []byte) { b[0] = 'X' }), KindDict, true); !errors.Is(err, ErrBadMagic) {
		t.Errorf("bad magic: %v", err)
	}
	if _, err := Open(mutate(func(b []byte) { binary.LittleEndian.PutUint16(b[4:], 99) }), KindDict, true); !errors.Is(err, ErrUnsupportedVersion) {
		t.Errorf("unsupported version: %v", err)
	}
	if _, err := Open(framed, KindPostings, true); !errors.Is(err, ErrWrongKind) {
		t.Errorf("wrong kind: %v", err)
	}
	if _, err := Open(mutate(func(b []byte) { b[len(b)-1] ^= 1 }), KindDict, true); !errors.Is(err, ErrChecksum) {
		t.Errorf("checksum: %v", err)
	}
	if _, err := Open(framed[:5], KindDict, true); !errors.Is(err, ErrShortFile) {
		t.Errorf("short file: %v", err)
	}
	// With verification off a payload flip passes, but header checks still run.
	flipped := mutate(func(b []byte) { b[8] ^= 1 })
	if _, err := Open(flipped, KindDict, false); err != nil {
		t.Errorf("verify=false should skip the CRC: %v", err)
	}
	if _, err := Open(mutate(func(b []byte) { b[0] = 0 }), KindDict, false); !errors.Is(err, ErrBadMagic) {
		t.Errorf("header must be checked even with verify=false: %v", err)
	}
}

func TestWriterEnforces4GiBLimit(t *testing.T) {
	old := maxPayload
	maxPayload = 16
	defer func() { maxPayload = old }()
	var buf bytes.Buffer
	fw, _ := NewWriter(&buf, KindDict)
	if _, err := fw.Write(make([]byte, 16)); err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write([]byte{1}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("17th byte: %v, want ErrTooLarge", err)
	}
}

// Opening must never panic on arbitrary bytes.
func FuzzFrameOpen(f *testing.F) {
	good, _ := Frame(KindDict, []byte("seed"))
	f.Add(good)
	f.Add([]byte{})
	f.Add([]byte("ATLS"))
	f.Fuzz(func(t *testing.T, b []byte) {
		p, err := Open(b, KindDict, true)
		if err == nil && len(p)+headerLen+footerLen != len(b) {
			t.Fatalf("payload length %d inconsistent with file length %d", len(p), len(b))
		}
	})
}

// BenchmarkDecodeBlock measures decoding one full 128-posting block with
// typical gaps (small, as in a frequent term) and large gaps (rare term).
func BenchmarkDecodeBlock(b *testing.B) {
	for _, tc := range []struct {
		name   string
		maxGap uint32
	}{{"small-gaps", 8}, {"large-gaps", 100000}} {
		rng := rand.New(rand.NewSource(5))
		docs, tfs := randomBlock(rng, BlockSize, -1, tc.maxGap)
		enc, _ := AppendBlock(nil, -1, docs, tfs)
		gd, gt := make([]uint32, len(docs)), make([]uint32, len(docs))
		b.Run(tc.name, func(b *testing.B) {
			b.SetBytes(int64(len(enc)))
			for i := 0; i < b.N; i++ {
				if _, err := DecodeBlock(enc, -1, gd, gt); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(len(enc))/float64(len(docs)), "bytes/posting")
		})
	}
}
