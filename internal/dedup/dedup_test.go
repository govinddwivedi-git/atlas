package dedup

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

func words(rng *rand.Rand, n int) []string {
	w := make([]string, n)
	for i := range w {
		w[i] = fmt.Sprintf("w%d", rng.Intn(5000))
	}
	return w
}

func TestIdenticalAndWhitespaceCaseInsensitive(t *testing.T) {
	a := "The quick brown fox jumps over the lazy dog."
	b := "  the QUICK   brown fox,\n jumps over the lazy dog!! "
	if Distance(Fingerprint(a), Fingerprint(b)) != 0 {
		t.Error("punctuation, case and whitespace must not matter")
	}
	if Fingerprint("") != 0 || Fingerprint("  ... ") != 0 {
		t.Error("no words, fingerprint 0")
	}
}

// Small edits to a long document move the fingerprint little; unrelated
// documents differ in about half the bits.
func TestSimilarCloseUnrelatedFar(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	var near, far []int
	for i := 0; i < 200; i++ {
		base := words(rng, 400)
		edited := append([]string(nil), base...)
		for e := 0; e < 4; e++ { // 1% of words changed
			edited[rng.Intn(len(edited))] = "changed"
		}
		other := words(rng, 400)
		fb := Fingerprint(strings.Join(base, " "))
		near = append(near, Distance(fb, Fingerprint(strings.Join(edited, " "))))
		far = append(far, Distance(fb, Fingerprint(strings.Join(other, " "))))
	}
	mean := func(x []int) float64 {
		s := 0
		for _, v := range x {
			s += v
		}
		return float64(s) / float64(len(x))
	}
	maxNear := 0
	minFar := 64
	for _, v := range near {
		maxNear = max(maxNear, v)
	}
	for _, v := range far {
		minFar = min(minFar, v)
	}
	t.Logf("1%% edit: mean distance %.1f (max %d); unrelated: mean %.1f (min %d)", mean(near), maxNear, mean(far), minFar)
	// What matters is separation: every lightly edited copy is closer to its
	// original than any unrelated document is. (A 1% word edit changes about 3%
	// of the 3-word shingles and moves the fingerprint by ~5 bits, so a
	// threshold of 3 catches only copies with edits well under 1%.)
	if maxNear >= minFar || mean(far) < 28 || mean(far) > 36 {
		t.Fatalf("near max %d, far min %d, far mean %.1f", maxNear, minFar, mean(far))
	}
}

// The pigeonhole index must find exactly what a scan over all fingerprints finds.
func TestIndexMatchesBruteForce(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	for k := 0; k <= MaxK; k++ {
		ix := NewIndex(k)
		var all []uint64
		found := 0
		for i := 0; i < 4000; i++ {
			var fp uint64
			if i > 0 && rng.Intn(3) == 0 { // a perturbation of an earlier one, 0..k+1 bits
				fp = all[rng.Intn(len(all))]
				for f := rng.Intn(k + 2); f > 0; f-- {
					fp ^= 1 << rng.Intn(64)
				}
			} else {
				fp = rng.Uint64()
			}
			want, wantOK := -1, false
			for id, o := range all {
				if Distance(o, fp) <= k {
					want, wantOK = id, true
					break
				}
			}
			got, ok := ix.Find(fp)
			if ok != wantOK || got != want {
				t.Fatalf("k=%d fp %x: index (%d,%v), brute force (%d,%v)", k, fp, got, ok, want, wantOK)
			}
			if ok {
				found++
			}
			all = append(all, fp)
			if id := ix.Add(fp); id != len(all)-1 {
				t.Fatalf("id %d", id)
			}
		}
		if found < 300 {
			t.Fatalf("k=%d: only %d duplicates found; the test is too easy", k, found)
		}
	}
}

func TestNewIndexRejectsBadK(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("k=4 accepted")
		}
	}()
	NewIndex(MaxK + 1)
}
