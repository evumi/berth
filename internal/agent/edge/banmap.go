package edge

import (
	"hash/maphash"
	"iter"
	"maps"
	"sync/atomic"
)

// banMap is a map read by every request and written a few times a minute. A reader takes no lock
// and writes nothing that other cores read, so a flood of refused requests does not queue up
// behind one cache line; a writer copies a small shard. Writers hold banTable.mu.
type banMap[K comparable] struct {
	seed   maphash.Seed
	shards [256]atomic.Pointer[map[K]*ban]
	n      atomic.Int64
}

func (m *banMap[K]) init() { m.seed = maphash.MakeSeed() }

func (m *banMap[K]) shard(k K) *atomic.Pointer[map[K]*ban] {
	return &m.shards[maphash.Comparable(m.seed, k)%uint64(len(m.shards))]
}

func (m *banMap[K]) get(k K) *ban {
	if s := m.shard(k).Load(); s != nil {
		return (*s)[k]
	}
	return nil
}

// set stores b, or removes the entry when b is nil.
func (m *banMap[K]) set(k K, b *ban) {
	p := m.shard(k)
	next := map[K]*ban{}
	if s := p.Load(); s != nil {
		next = maps.Clone(*s)
	}
	n := len(next)
	if b == nil {
		delete(next, k)
	} else {
		next[k] = b
	}
	m.n.Add(int64(len(next) - n))
	p.Store(&next)
}

// all may be changed while it is walked.
func (m *banMap[K]) all() iter.Seq2[K, *ban] {
	return func(yield func(K, *ban) bool) {
		for i := range m.shards {
			if s := m.shards[i].Load(); s != nil {
				for k, b := range *s {
					if !yield(k, b) {
						return
					}
				}
			}
		}
	}
}
