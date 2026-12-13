package index

import (
	"math/rand"
	"reflect"
	"testing"

	"github.com/govinddwivedi-git/atlas/internal/analysis"
)

var an = analysis.New(analysis.DefaultOptions)

func doc(ext, title, body string) Document {
	return Document{ExtID: ext, Title: an.Analyze(title), Body: an.Analyze(body)}
}

// Three tiny documents whose postings can be written out by hand.
//
//	d0  title "Cell division"   body "cells divide cells"        -> body: cell x2, divid x1
//	d1  title "Heart"           body "statins protect the heart" -> body: statin, protect, heart (the removed)
//	d2  title "Cell cycle"      body "cell"                      -> body: cell
func tiny(t *testing.T) *Mem {
	t.Helper()
	m := NewMem()
	for _, d := range []Document{
		doc("d0", "Cell division", "cells divide cells"),
		doc("d1", "Heart", "statins protect the heart"),
		doc("d2", "Cell cycle", "cell"),
	} {
		if _, err := m.Add(d); err != nil {
			t.Fatal(err)
		}
	}
	return m
}

func collect(it PostingsIterator) (docs []DocID, tfs []uint32) {
	for d := it.DocID(); d != NoMoreDocs; d = it.Next() {
		docs = append(docs, d)
		tfs = append(tfs, it.Freq())
	}
	return
}

func TestPostingsAndStats(t *testing.T) {
	m := tiny(t)
	if m.NumDocs() != 3 {
		t.Fatalf("NumDocs = %d", m.NumDocs())
	}

	docs, tfs := collect(m.Postings(TermKey{FieldBody, "cell"}))
	if !reflect.DeepEqual(docs, []DocID{0, 2}) || !reflect.DeepEqual(tfs, []uint32{2, 1}) {
		t.Errorf("body/cell postings = %v %v, want docs [0 2] tfs [2 1]", docs, tfs)
	}
	docs, tfs = collect(m.Postings(TermKey{FieldTitle, "cell"}))
	if !reflect.DeepEqual(docs, []DocID{0, 2}) || !reflect.DeepEqual(tfs, []uint32{1, 1}) {
		t.Errorf("title/cell postings = %v %v", docs, tfs)
	}
	if m.DF(TermKey{FieldBody, "cell"}) != 2 || m.DF(TermKey{FieldBody, "heart"}) != 1 || m.DF(TermKey{FieldBody, "nope"}) != 0 {
		t.Error("DF wrong")
	}
	// The same word in two fields is two different postings lists.
	if m.DF(TermKey{FieldTitle, "heart"}) != 1 || m.DF(TermKey{FieldBody, "heart"}) != 1 {
		t.Error("field separation wrong")
	}

	// Lengths: "cells divide cells" = 3 tokens; "statins protect the heart" = 3
	// (the stop word is not counted); "cell" = 1.
	wantBody := []uint32{3, 3, 1}
	for d, w := range wantBody {
		if got := m.DocLen(FieldBody, DocID(d)); got != w {
			t.Errorf("body len of d%d = %d, want %d", d, got, w)
		}
	}
	if m.TotalLen(FieldBody) != 7 || m.TotalLen(FieldTitle) != 5 {
		t.Errorf("TotalLen body=%d title=%d, want 7 and 5", m.TotalLen(FieldBody), m.TotalLen(FieldTitle))
	}
	if m.ExternalID(1) != "d1" {
		t.Errorf("ExternalID(1) = %q", m.ExternalID(1))
	}
}

func TestAbsentTermIsEmptyNotNil(t *testing.T) {
	it := tiny(t).Postings(TermKey{FieldBody, "zzz"})
	if it == nil || it.DocID() != NoMoreDocs || it.Next() != NoMoreDocs || it.Advance(5) != NoMoreDocs {
		t.Fatal("absent term must give an exhausted iterator")
	}
}

func TestDuplicateExternalIDRejected(t *testing.T) {
	m := tiny(t)
	if _, err := m.Add(doc("d1", "x", "y")); err == nil {
		t.Fatal("expected duplicate external id error")
	}
	if m.NumDocs() != 3 {
		t.Fatal("a rejected document must not change the index")
	}
}

func TestTermsAreOrdered(t *testing.T) {
	keys := tiny(t).Terms()
	for i := 1; i < len(keys); i++ {
		if !keys[i-1].Less(keys[i]) {
			t.Fatalf("keys not strictly ordered at %d: %v", i, keys)
		}
	}
}

// Advance must behave like "scan forward until doc >= target", checked against
// a plain linear scan on random postings lists and random targets.
func TestAdvanceMatchesLinearScan(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for trial := 0; trial < 300; trial++ {
		var all []DocID
		for d := DocID(0); d < 200; d++ {
			if rng.Intn(4) == 0 {
				all = append(all, d)
			}
		}
		pl := &postingsList{docs: all, tfs: make([]uint32, len(all))}
		fast, slow := &memIter{pl: pl}, &memIter{pl: pl}
		var target DocID
		for step := 0; step < 20; step++ {
			target += DocID(rng.Intn(15)) // targets never go backwards, but may repeat
			got := fast.Advance(target)
			for slow.DocID() != NoMoreDocs && slow.DocID() < target {
				slow.Next()
			}
			if got != slow.DocID() {
				t.Fatalf("trial %d: Advance(%d) = %d, linear scan = %d", trial, target, got, slow.DocID())
			}
		}
	}
}

func TestAdvanceNeverMovesBackwards(t *testing.T) {
	pl := &postingsList{docs: []DocID{3, 7, 9}, tfs: []uint32{1, 1, 1}}
	it := &memIter{pl: pl}
	if it.Advance(7) != 7 || it.Advance(2) != 7 || it.Advance(7) != 7 {
		t.Fatal("Advance moved backwards or skipped a posting")
	}
	if it.Advance(10) != NoMoreDocs || it.Advance(0) != NoMoreDocs {
		t.Fatal("exhausted iterator must stay exhausted")
	}
}
