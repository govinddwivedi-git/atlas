package docstore

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func sample(i int) Doc {
	return Doc{URL: fmt.Sprintf("https://example.test/p/%d", i), Title: fmt.Sprintf("Title %d ü日本", i),
		Text: strings.Repeat(fmt.Sprintf("word%d ", i), i%50), Fetched: int64(1_700_000_000 + i)}
}

func TestRoundTripAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "docs.dat")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		id, err := s.Append(sample(i))
		if err != nil || int(id) != i {
			t.Fatalf("append %d: id %d err %v", i, id, err)
		}
	}
	check := func(s *Store) {
		if s.Len() != 200 {
			t.Fatalf("len %d", s.Len())
		}
		for _, i := range []int{0, 1, 99, 199} {
			got, err := s.Get(uint32(i))
			if err != nil || !reflect.DeepEqual(got, sample(i)) {
				t.Fatalf("doc %d: %+v %v", i, got, err)
			}
		}
		if _, err := s.Get(200); err != ErrNotFound {
			t.Fatalf("missing doc: %v", err)
		}
	}
	check(s)
	s.Close()
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	check(s)
	if id, _ := s.Append(sample(200)); id != 200 {
		t.Fatalf("append after reopen got id %d", id)
	}
}

func TestEmptyDocument(t *testing.T) {
	s, _ := Open(filepath.Join(t.TempDir(), "d"))
	defer s.Close()
	id, err := s.Append(Doc{})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.Get(id); err != nil || got != (Doc{}) {
		t.Fatalf("%+v %v", got, err)
	}
}

// Cutting the file at every byte position must recover exactly the complete
// records before the cut, drop the rest, and allow appending again.
func TestTornTailAtEveryByte(t *testing.T) {
	dir := t.TempDir()
	full := filepath.Join(dir, "full")
	s, _ := Open(full)
	var ends []int64
	for i := 0; i < 6; i++ {
		s.Append(sample(i))
		ends = append(ends, s.end)
	}
	s.Close()
	data, _ := os.ReadFile(full)
	for cut := 0; cut <= len(data); cut++ {
		p := filepath.Join(dir, fmt.Sprintf("cut%d", cut))
		os.WriteFile(p, data[:cut], 0o644)
		s, err := Open(p)
		if err != nil {
			t.Fatalf("cut %d: %v", cut, err)
		}
		want := 0
		for _, e := range ends {
			if int64(cut) >= e {
				want++
			}
		}
		if s.Len() != want {
			t.Fatalf("cut %d: %d docs, want %d", cut, s.Len(), want)
		}
		if id, err := s.Append(sample(99)); err != nil || int(id) != want {
			t.Fatalf("cut %d: append %d %v", cut, id, err)
		}
		s.Close()
		s, err = Open(p)
		if err != nil || s.Len() != want+1 || s.Dropped != 0 {
			t.Fatalf("cut %d: reopen %v len %d dropped %d", cut, err, s.Len(), s.Dropped)
		}
		s.Close()
	}
}

// A damaged record in the middle is an error, never silently dropped.
func TestMidFileCorruptionIsAnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "d")
	s, _ := Open(path)
	for i := 0; i < 5; i++ {
		s.Append(sample(i))
	}
	mid := s.offs[2] + 10
	s.Close()
	data, _ := os.ReadFile(path)
	data[mid] ^= 0xff
	os.WriteFile(path, data, 0o644)
	if _, err := Open(path); err == nil || !strings.Contains(err.Error(), "corrupt") {
		t.Fatalf("want corruption error, got %v", err)
	}
}

func TestFlippedByteIsDetectedOnGet(t *testing.T) {
	path := filepath.Join(t.TempDir(), "d")
	s, _ := Open(path)
	s.Append(sample(7))
	defer s.Close()
	b := []byte{0}
	s.f.ReadAt(b, s.offs[0]+6)
	b[0] ^= 1
	s.f.WriteAt(b, s.offs[0]+6)
	if _, err := s.Get(0); err == nil {
		t.Fatal("damage not detected")
	}
}

func FuzzDecode(f *testing.F) {
	f.Add(encode(sample(3)))
	f.Add([]byte{})
	f.Add([]byte{0xff, 0xff, 0xff})
	f.Fuzz(func(t *testing.T, b []byte) {
		d, err := decode(b)
		if err == nil { // whatever decodes must re-encode to the same bytes
			if string(encode(d)) != string(b) {
				// varints are not canonical in general; only require it decodes back equal
				d2, err2 := decode(encode(d))
				if err2 != nil || d2 != d {
					t.Fatalf("re-encode mismatch: %+v", d)
				}
			}
		}
	})
}
