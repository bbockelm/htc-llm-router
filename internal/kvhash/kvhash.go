// Package kvhash guesses which worker's KV cache holds the start of a prompt.
//
// A prompt becomes a chain of hashes, one per block, each covering everything
// before it. Two prompts that begin the same share the start of their chains.
package kvhash

import (
	"container/list"
	"hash/fnv"
)

// BlockBytes is the size of a block, about 256 tokens.
const BlockBytes = 1024

// maxBlocks bounds the chain of a very long prompt.
const maxBlocks = 2048

// Chain hashes a prompt. Prompts with different salts share nothing.
func Chain(salt string, parts ...[]byte) []uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(salt))
	var out []uint64
	room := BlockBytes
	for _, p := range parts {
		for len(p) > 0 {
			n := min(room, len(p))
			_, _ = h.Write(p[:n])
			p = p[n:]
			if room -= n; room == 0 {
				out = append(out, h.Sum64())
				room = BlockBytes
				if len(out) == maxBlocks {
					return out
				}
			}
		}
	}
	return out
}

// Set is the blocks one worker is believed to hold, least recently used out
// first. It is not safe for concurrent use.
type Set struct {
	cap   int
	order *list.List
	items map[uint64]*list.Element
}

// NewSet returns a set of at most capacity blocks.
func NewSet(capacity int) *Set {
	return &Set{cap: max(capacity, 1), order: list.New(), items: map[uint64]*list.Element{}}
}

// Match returns how many leading blocks of the chain are present.
func (s *Set) Match(chain []uint64) int {
	for i, h := range chain {
		if _, ok := s.items[h]; !ok {
			return i
		}
	}
	return len(chain)
}

// Add records a chain. The tail goes in first so that it is evicted first: a
// block is useless without the ones before it.
func (s *Set) Add(chain []uint64) {
	for i := len(chain) - 1; i >= 0; i-- {
		if e, ok := s.items[chain[i]]; ok {
			s.order.MoveToFront(e)
			continue
		}
		s.items[chain[i]] = s.order.PushFront(chain[i])
	}
	for s.order.Len() > s.cap {
		e := s.order.Back()
		delete(s.items, e.Value.(uint64))
		s.order.Remove(e)
	}
}

// Len is the number of blocks held.
func (s *Set) Len() int { return s.order.Len() }
