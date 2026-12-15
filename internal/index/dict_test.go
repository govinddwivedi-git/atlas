package index

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"testing"
)

type dictEntry struct {
	key  TermKey
	info TermInfo
}

// randomEntries makes n distinct sorted keys with heavy shared prefixes, both
// fields, short and long terms and non-ASCII bytes.
func randomEntries(rng *rand.Rand, n int) []dictEntry {
	stems := []string{"", "a", "ab", "abc", "os.path.", "net/http", "über", "日本", "x", "xy", "xyz", "z"}
	seen := map[TermKey]bool{}
	var keys []TermKey
	for len(keys) < n {
		term := stems[rng.Intn(len(stems))]
		for i := rng.Intn(6); i >= 0; i-- {
			term += string(rune('a' + rng.Intn(4)))
		}
		if term == "" {
			continue
		}
		k := TermKey{Field: uint8(rng.Intn(NumFields)), Term: term}
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].Less(keys[j]) })
	out := make([]dictEntry, n)
	for i, k := range keys {
		ti := TermInfo{
			DF: 1 + uint32(rng.Intn(1000)), TotalTF: uint64(rng.Intn(100000)),
			PostingsOff: uint64(rng.Intn(1 << 30)), PositionsOff: uint64(rng.Intn(1 << 30)),
		}
		if SingleBlock(ti.DF) { // bounds live in the dictionary only for short lists
			ti.MaxTF, ti.MinLen = 1+uint32(rng.Intn(50)), uint32(rng.Intn(1<<20))
		}
		out[i] = dictEntry{k, ti}
	}
	return out
}

func buildDict(t testing.TB, entries []dictEntry) []byte {
	t.Helper()
	var b dictBuilder
	for _, e := range entries {
		if err := b.add(e.key, e.info); err != nil {
			t.Fatal(err)
		}
	}
	payload, err := b.finish()
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func TestDictRoundTripAtBlockBoundaries(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for _, n := range []int{0, 1, 2, 15, 16, 17, 31, 32, 33, 100, 1000} {
		entries := randomEntries(rng, n)
		d, err := OpenDict(buildDict(t, entries))
		if err != nil {
			t.Fatalf("n=%d: %v", n, err)
		}
		if d.NumTerms() != n {
			t.Fatalf("n=%d: NumTerms = %d", n, d.NumTerms())
		}
		// Iteration returns every key, in order, with its info.
		i := 0
		if err := d.Each(func(k TermKey, info TermInfo) bool {
			if i >= n || k != entries[i].key || info != entries[i].info {
				t.Fatalf("n=%d entry %d: got %v %+v", n, i, k, info)
			}
			i++
			return true
		}); err != nil || i != n {
			t.Fatalf("n=%d: Each visited %d, err %v", n, i, err)
		}
		// Every key is found with its own info.
		for _, e := range entries {
			info, ok, err := d.Lookup(e.key)
			if err != nil || !ok || info != e.info {
				t.Fatalf("n=%d: Lookup(%v) = %+v %v %v, want %+v", n, e.key, info, ok, err, e.info)
			}
		}
	}
}

// Keys that are absent must not be found: before the first, between any two
// neighbours, after the last, and in the other field.
func TestDictLookupMisses(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	entries := randomEntries(rng, 200)
	present := map[TermKey]bool{}
	for _, e := range entries {
		present[e.key] = true
	}
	d, err := OpenDict(buildDict(t, entries))
	if err != nil {
		t.Fatal(err)
	}
	var probes []TermKey
	probes = append(probes, TermKey{0, ""}, TermKey{0, "\x00"}, TermKey{NumFields, "a"}, TermKey{255, "zzzz"})
	for _, e := range entries {
		probes = append(probes,
			TermKey{e.key.Field, e.key.Term + "\x00"},            // just after e
			TermKey{e.key.Field, e.key.Term + "zzzzzzzz"},        // after e, after its prefix-neighbours
			TermKey{e.key.Field, e.key.Term[:len(e.key.Term)-1]}, // a proper prefix of e
			TermKey{1 - e.key.Field, e.key.Term})                 // same term, other field
	}
	for _, p := range probes {
		_, ok, err := d.Lookup(p)
		if err != nil {
			t.Fatalf("Lookup(%v): %v", p, err)
		}
		if ok != present[p] {
			t.Fatalf("Lookup(%v) found=%v, present=%v", p, ok, present[p])
		}
	}
}

func TestDictBuilderRejectsBadOrder(t *testing.T) {
	var b dictBuilder
	if err := b.add(TermKey{0, "b"}, TermInfo{}); err != nil {
		t.Fatal(err)
	}
	for _, k := range []TermKey{{0, "b"}, {0, "a"}} {
		if err := b.add(k, TermInfo{}); err == nil {
			t.Errorf("add(%v) after b was accepted", k)
		}
	}
	if err := b.add(TermKey{1, "a"}, TermInfo{}); err != nil {
		t.Errorf("field 1 sorts after field 0: %v", err)
	}
}

// Front coding must actually save space on keys with long shared prefixes.
func TestDictFrontCodingSavesSpace(t *testing.T) {
	var entries []dictEntry
	naive := 0
	for i := 0; i < 1600; i++ {
		term := fmt.Sprintf("org.example.package.class%05d", i)
		entries = append(entries, dictEntry{TermKey{1, term}, TermInfo{DF: 1}})
		naive += len(term) + 1
	}
	payload := buildDict(t, entries)
	// Subtract the fixed per-entry numbers (about 6 bytes) to compare keys only.
	keyBytes := len(payload) - 6*len(entries)
	t.Logf("naive key bytes %d, front-coded payload %d (keys about %d)", naive, len(payload), keyBytes)
	if keyBytes > naive/2 {
		t.Errorf("front coding saved too little: %d vs naive %d", keyBytes, naive)
	}
}

// A damaged dictionary (the real files are CRC-protected, but the decoder must
// still be safe on its own) is reported or tolerated, never a panic or hang.
func TestDictCorruptionNeverPanics(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	good := buildDict(t, randomEntries(rng, 70))
	touch := func(b []byte) {
		d, err := OpenDict(b)
		if err != nil {
			return
		}
		d.Each(func(TermKey, TermInfo) bool { return true })
		d.Lookup(TermKey{1, "abc"})
		d.Lookup(TermKey{0, "zzz"})
	}
	for n := 0; n < len(good); n++ { // every truncation
		touch(good[:n])
	}
	for i := range good { // every single-byte change
		for _, mask := range []byte{0x01, 0x80, 0xff} {
			bad := append([]byte(nil), good...)
			bad[i] ^= mask
			touch(bad)
		}
	}
}

func TestDictRejectsInconsistentTrailer(t *testing.T) {
	good := buildDict(t, randomEntries(rand.New(rand.NewSource(4)), 40)) // 3 blocks
	// 16 more terms means 4 blocks would be needed: caught when opening.
	bad := append([]byte(nil), good...)
	bad[len(bad)-12] += 16
	if _, err := OpenDict(bad); !errors.Is(err, ErrCorruptDict) {
		t.Fatalf("numTerms+16: err = %v, want ErrCorruptDict", err)
	}
	// One more term still fits 3 blocks, so opening succeeds, but decoding the
	// last block must run out of bytes and report corruption, not invent data.
	bad = append([]byte(nil), good...)
	bad[len(bad)-12]++
	d, err := OpenDict(bad)
	if err != nil {
		t.Fatalf("numTerms+1 should open: %v", err)
	}
	if err := d.Each(func(TermKey, TermInfo) bool { return true }); !errors.Is(err, ErrCorruptDict) {
		t.Fatalf("numTerms+1: Each err = %v, want ErrCorruptDict", err)
	}
	if _, err := OpenDict(good[:5]); !errors.Is(err, ErrCorruptDict) {
		t.Fatalf("short payload: %v", err)
	}
}

func FuzzOpenDict(f *testing.F) {
	rng := rand.New(rand.NewSource(5))
	f.Add(buildDict(f, randomEntries(rng, 40)))
	f.Add(buildDict(f, nil))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, b []byte) {
		d, err := OpenDict(b)
		if err != nil {
			return
		}
		var prev []byte
		d.Each(func(k TermKey, _ TermInfo) bool {
			cur := appendKey(nil, k)
			if prev != nil && bytes.Compare(prev, cur) >= 0 {
				// Not an error for a corrupt dictionary; just ensure no panic.
			}
			prev = cur
			return true
		})
		d.Lookup(TermKey{1, "abc"})
	})
}
