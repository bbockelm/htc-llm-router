package kvhash

import (
	"bytes"
	"slices"
	"testing"
)

func TestChain(t *testing.T) {
	a := bytes.Repeat([]byte("a"), 3*BlockBytes)
	b := append(bytes.Clone(a[:2*BlockBytes]), bytes.Repeat([]byte("b"), 2*BlockBytes)...)
	ca, cb := Chain("s", a), Chain("s", b)
	if len(ca) != 3 || len(cb) != 4 || !slices.Equal(ca[:2], cb[:2]) || ca[2] == cb[2] {
		t.Errorf("%v %v", ca, cb)
	}
	if !slices.Equal(ca, Chain("s", a[:100], a[100:])) {
		t.Error("the way the prompt is cut up matters")
	}
	if Chain("t", a)[0] == ca[0] {
		t.Error("the salt does not matter")
	}
}

func TestSetEvictsTailsFirst(t *testing.T) {
	s := NewSet(4)
	s.Add([]uint64{1, 2, 3})
	s.Add([]uint64{1, 8, 9})
	if s.Len() != 4 || s.Match([]uint64{1, 2, 3}) != 1 && s.Match([]uint64{1, 2, 3}) != 2 {
		t.Errorf("len %d, match %d", s.Len(), s.Match([]uint64{1, 2, 3}))
	}
	if s.Match([]uint64{1, 8, 9}) != 3 || s.Match([]uint64{7}) != 0 {
		t.Error("newest chain is not whole")
	}
}
