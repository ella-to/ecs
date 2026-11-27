package ecs

import "fmt"

// defaultChunkSize is used by EachChunk when chunkSize <= 0. 1024 elements keeps
// typical component structs (16–64 bytes) inside L1/L2 cache per chunk.
const defaultChunkSize = 1024

type groupState struct {
	w           *World
	storages    []storage
	mask        uint64
	size        uint32
	arity       uint8
	hasOverflow bool
}

func (g *groupState) contains(index uint32) bool {
	if g.mask != 0 && (g.w.masks[index]&g.mask) != g.mask {
		return false
	}
	if g.hasOverflow {
		for _, st := range g.storages {
			if st.denseIndex(index) == none {
				return false
			}
		}
	}
	return true
}

func (g *groupState) pack() {
	driver := g.storages[0]
	for _, st := range g.storages[1:] {
		if st.storageLen() < driver.storageLen() {
			driver = st
		}
	}
	n := uint32(driver.storageLen())
	for d := range n {
		index := driver.entityAt(d).index()
		if !g.contains(index) {
			continue
		}
		slot := g.size
		for _, st := range g.storages {
			st.swapDense(st.denseIndex(index), slot)
		}
		g.size++
	}
}

func (g *groupState) onInsert(index uint32) {
	if !g.contains(index) {
		return
	}
	slot := g.size
	for _, st := range g.storages {
		st.swapDense(st.denseIndex(index), slot)
	}
	g.size++
}

func (g *groupState) onRemove(d uint32) {
	g.size--
	last := g.size
	if d == last {
		return
	}
	for _, st := range g.storages {
		st.swapDense(d, last)
	}
}

func (g *groupState) swapAll(i, j uint32) {
	if i == j {
		return
	}
	for _, st := range g.storages {
		st.swapDense(i, j)
	}
}

// sort orders [0 : size) in ascending entity-index order in lock-step across
// every storage in the group, then sorts each storage's tail [size : len).
func (g *groupState) sort() {
	n := int(g.size)
	if n > 1 {
		lead := g.storages[0]
		siftDown := func(root, end int) {
			for {
				child := 2*root + 1
				if child >= end {
					return
				}
				if child+1 < end && lead.entityAt(uint32(child)).index() < lead.entityAt(uint32(child+1)).index() {
					child++
				}
				if lead.entityAt(uint32(root)).index() >= lead.entityAt(uint32(child)).index() {
					return
				}
				g.swapAll(uint32(root), uint32(child))
				root = child
			}
		}
		for start := n/2 - 1; start >= 0; start-- {
			siftDown(start, n)
		}
		for end := n - 1; end > 0; end-- {
			g.swapAll(0, uint32(end))
			siftDown(0, end)
		}
	}
	for _, st := range g.storages {
		st.sortRange(g.size, uint32(st.storageLen()))
		st.checkIdentity()
	}
}

func (w *World) registerGroup(storages ...storage) *groupState {
	for i := range storages {
		for j := i + 1; j < len(storages); j++ {
			if storages[i] == storages[j] {
				panic(fmt.Sprintf("ecs: duplicate component type %s in group", storages[i].typeName()))
			}
		}
	}
	if first := storages[0].ownerGroup(); first != nil && int(first.arity) == len(storages) {
		same := true
		for _, st := range storages[1:] {
			if st.ownerGroup() != first {
				same = false
				break
			}
		}
		if same {
			return first
		}
	}
	for _, st := range storages {
		if st.ownerGroup() != nil {
			panic(fmt.Sprintf("ecs: component %s is already owned by another group; use Query or Storage.Sort instead", st.typeName()))
		}
	}

	g := &groupState{
		w:        w,
		storages: storages,
		arity:    uint8(len(storages)),
	}
	for _, st := range storages {
		if bit := st.storageBit(); bit != 0 {
			g.mask |= bit
		} else {
			g.hasOverflow = true
		}
		st.setOwnerGroup(g)
	}
	w.groups = append(w.groups, g)
	g.pack()
	return g
}

// Group2 is an owning component group over A and B.
//
// Unlike a general Query2, an owning group keeps all entities that have both A
// and B permanently packed in lock-step at indices [0 : Len()) of both
// storages — even under heavy entity spawn/destroy churn. Iteration performs
// zero sparse lookups and streams contiguous slices linearly for maximum CPU
// prefetching.
//
// Each component type can be owned by at most one Group in a World. Calling
// World.Group2 with the same component set returns the same underlying group.
// Queries over the same component set automatically benefit from the group's
// lock-step layout as well.
type Group2[A, B any] struct {
	w     *World
	state *groupState
	a     *Storage[A]
	b     *Storage[B]
}

// Group2 returns (or creates) an owning group packing components A and B in
// lock-step.
func (w *World) Group2[A, B any]() Group2[A, B] {
	a, b := w.Storage[A](), w.Storage[B]()
	state := w.registerGroup(a, b)
	return Group2[A, B]{w: w, state: state, a: a, b: b}
}

// Len returns the exact number of entities in the group.
func (g Group2[A, B]) Len() int { return int(g.state.size) }

// Sort orders the group in ascending entity-index order in lock-step.
func (g Group2[A, B]) Sort() { g.state.sort() }

// Slices returns the raw contiguous, lock-step slices for all entities in the
// group: entities[i], a[i], and b[i] belong to the same entity.
// Do not perform structural changes to the world while iterating these slices.
func (g Group2[A, B]) Slices() ([]Entity, []A, []B) {
	n := int(g.state.size)
	return g.a.entities[:n:n], g.a.dense[:n:n], g.b.dense[:n:n]
}

// Each calls fn for every entity in the group. Iteration runs backwards so
// destroying the current entity or removing A/B from it is safe.
func (g Group2[A, B]) Each(fn func(Entity, *A, *B)) {
	n := int(g.state.size)
	if n == 0 {
		return
	}
	ae, ad, bd := g.a.entities[:n], g.a.dense[:n], g.b.dense[:n]
	for i := n - 1; i >= 0; i-- {
		fn(ae[i], &ad[i], &bd[i])
	}
}

// EachChunk calls fn with contiguous, lock-step slices of up to chunkSize
// elements (default 1024 if chunkSize <= 0). No structural changes are allowed
// during iteration.
func (g Group2[A, B]) EachChunk(chunkSize int, fn func([]Entity, []A, []B)) {
	n := int(g.state.size)
	if n == 0 {
		return
	}
	if chunkSize <= 0 {
		chunkSize = defaultChunkSize
	}
	ae, ad, bd := g.a.entities[:n], g.a.dense[:n], g.b.dense[:n]
	for lo := 0; lo < n; lo += chunkSize {
		hi := min(lo+chunkSize, n)
		fn(ae[lo:hi:hi], ad[lo:hi:hi], bd[lo:hi:hi])
	}
}

// EachParallel calls fn for every entity in the group across worker goroutines.
// Slot indices are dense in [0, Len()) with no gaps.
func (g Group2[A, B]) EachParallel(workers int, fn func(int, Entity, *A, *B)) {
	n := int(g.state.size)
	if n == 0 {
		return
	}
	ae, ad, bd := g.a.entities[:n], g.a.dense[:n], g.b.dense[:n]
	dispatchRange(g.w.pool, n, workers, func(lo, hi int) {
		for i := lo; i < hi; i++ {
			fn(i, ae[i], &ad[i], &bd[i])
		}
	})
}

// EachChunkParallel splits the group into cache-line-aligned contiguous slices
// and calls fn(offset, entities, a, b) concurrently across workers. Element k
// of a chunk corresponds to global dense slot offset+k.
func (g Group2[A, B]) EachChunkParallel(workers int, fn func(int, []Entity, []A, []B)) {
	n := int(g.state.size)
	if n == 0 {
		return
	}
	ae, ad, bd := g.a.entities[:n], g.a.dense[:n], g.b.dense[:n]
	dispatchRange(g.w.pool, n, workers, func(lo, hi int) {
		fn(lo, ae[lo:hi:hi], ad[lo:hi:hi], bd[lo:hi:hi])
	})
}

// Group3 is an owning component group over A, B, and C.
type Group3[A, B, C any] struct {
	w     *World
	state *groupState
	a     *Storage[A]
	b     *Storage[B]
	c     *Storage[C]
}

// Group3 returns (or creates) an owning group packing components A, B, and C
// in lock-step.
func (w *World) Group3[A, B, C any]() Group3[A, B, C] {
	a, b, c := w.Storage[A](), w.Storage[B](), w.Storage[C]()
	state := w.registerGroup(a, b, c)
	return Group3[A, B, C]{w: w, state: state, a: a, b: b, c: c}
}

// Len returns the exact number of entities in the group.
func (g Group3[A, B, C]) Len() int { return int(g.state.size) }

// Sort orders the group in ascending entity-index order in lock-step.
func (g Group3[A, B, C]) Sort() { g.state.sort() }

// Slices returns the raw contiguous, lock-step slices for all entities in the
// group.
func (g Group3[A, B, C]) Slices() ([]Entity, []A, []B, []C) {
	n := int(g.state.size)
	return g.a.entities[:n:n], g.a.dense[:n:n], g.b.dense[:n:n], g.c.dense[:n:n]
}

// Each calls fn for every entity in the group. Iteration runs backwards so
// destroying the current entity or removing A/B/C from it is safe.
func (g Group3[A, B, C]) Each(fn func(Entity, *A, *B, *C)) {
	n := int(g.state.size)
	if n == 0 {
		return
	}
	ae, ad, bd, cd := g.a.entities[:n], g.a.dense[:n], g.b.dense[:n], g.c.dense[:n]
	for i := n - 1; i >= 0; i-- {
		fn(ae[i], &ad[i], &bd[i], &cd[i])
	}
}

// EachChunk calls fn with contiguous, lock-step slices of up to chunkSize
// elements (default 1024 if chunkSize <= 0).
func (g Group3[A, B, C]) EachChunk(chunkSize int, fn func([]Entity, []A, []B, []C)) {
	n := int(g.state.size)
	if n == 0 {
		return
	}
	if chunkSize <= 0 {
		chunkSize = defaultChunkSize
	}
	ae, ad, bd, cd := g.a.entities[:n], g.a.dense[:n], g.b.dense[:n], g.c.dense[:n]
	for lo := 0; lo < n; lo += chunkSize {
		hi := min(lo+chunkSize, n)
		fn(ae[lo:hi:hi], ad[lo:hi:hi], bd[lo:hi:hi], cd[lo:hi:hi])
	}
}

// EachParallel calls fn for every entity in the group across worker goroutines.
func (g Group3[A, B, C]) EachParallel(workers int, fn func(int, Entity, *A, *B, *C)) {
	n := int(g.state.size)
	if n == 0 {
		return
	}
	ae, ad, bd, cd := g.a.entities[:n], g.a.dense[:n], g.b.dense[:n], g.c.dense[:n]
	dispatchRange(g.w.pool, n, workers, func(lo, hi int) {
		for i := lo; i < hi; i++ {
			fn(i, ae[i], &ad[i], &bd[i], &cd[i])
		}
	})
}

// EachChunkParallel splits the group into cache-line-aligned contiguous slices
// and calls fn(offset, entities, a, b, c) concurrently across workers.
func (g Group3[A, B, C]) EachChunkParallel(workers int, fn func(int, []Entity, []A, []B, []C)) {
	n := int(g.state.size)
	if n == 0 {
		return
	}
	ae, ad, bd, cd := g.a.entities[:n], g.a.dense[:n], g.b.dense[:n], g.c.dense[:n]
	dispatchRange(g.w.pool, n, workers, func(lo, hi int) {
		fn(lo, ae[lo:hi:hi], ad[lo:hi:hi], bd[lo:hi:hi], cd[lo:hi:hi])
	})
}

// Group4 is an owning component group over A, B, C, and D.
type Group4[A, B, C, D any] struct {
	w     *World
	state *groupState
	a     *Storage[A]
	b     *Storage[B]
	c     *Storage[C]
	d     *Storage[D]
}

// Group4 returns (or creates) an owning group packing components A, B, C, and D
// in lock-step.
func (w *World) Group4[A, B, C, D any]() Group4[A, B, C, D] {
	a, b, c, d := w.Storage[A](), w.Storage[B](), w.Storage[C](), w.Storage[D]()
	state := w.registerGroup(a, b, c, d)
	return Group4[A, B, C, D]{w: w, state: state, a: a, b: b, c: c, d: d}
}

// Len returns the exact number of entities in the group.
func (g Group4[A, B, C, D]) Len() int { return int(g.state.size) }

// Sort orders the group in ascending entity-index order in lock-step.
func (g Group4[A, B, C, D]) Sort() { g.state.sort() }

// Slices returns the raw contiguous, lock-step slices for all entities in the
// group.
func (g Group4[A, B, C, D]) Slices() ([]Entity, []A, []B, []C, []D) {
	n := int(g.state.size)
	return g.a.entities[:n:n], g.a.dense[:n:n], g.b.dense[:n:n], g.c.dense[:n:n], g.d.dense[:n:n]
}

// Each calls fn for every entity in the group. Iteration runs backwards so
// destroying the current entity or removing A/B/C/D from it is safe.
func (g Group4[A, B, C, D]) Each(fn func(Entity, *A, *B, *C, *D)) {
	n := int(g.state.size)
	if n == 0 {
		return
	}
	ae, ad, bd, cd, dd := g.a.entities[:n], g.a.dense[:n], g.b.dense[:n], g.c.dense[:n], g.d.dense[:n]
	for i := n - 1; i >= 0; i-- {
		fn(ae[i], &ad[i], &bd[i], &cd[i], &dd[i])
	}
}

// EachChunk calls fn with contiguous, lock-step slices of up to chunkSize
// elements (default 1024 if chunkSize <= 0).
func (g Group4[A, B, C, D]) EachChunk(chunkSize int, fn func([]Entity, []A, []B, []C, []D)) {
	n := int(g.state.size)
	if n == 0 {
		return
	}
	if chunkSize <= 0 {
		chunkSize = defaultChunkSize
	}
	ae, ad, bd, cd, dd := g.a.entities[:n], g.a.dense[:n], g.b.dense[:n], g.c.dense[:n], g.d.dense[:n]
	for lo := 0; lo < n; lo += chunkSize {
		hi := min(lo+chunkSize, n)
		fn(ae[lo:hi:hi], ad[lo:hi:hi], bd[lo:hi:hi], cd[lo:hi:hi], dd[lo:hi:hi])
	}
}

// EachParallel calls fn for every entity in the group across worker goroutines.
func (g Group4[A, B, C, D]) EachParallel(workers int, fn func(int, Entity, *A, *B, *C, *D)) {
	n := int(g.state.size)
	if n == 0 {
		return
	}
	ae, ad, bd, cd, dd := g.a.entities[:n], g.a.dense[:n], g.b.dense[:n], g.c.dense[:n], g.d.dense[:n]
	dispatchRange(g.w.pool, n, workers, func(lo, hi int) {
		for i := lo; i < hi; i++ {
			fn(i, ae[i], &ad[i], &bd[i], &cd[i], &dd[i])
		}
	})
}

// EachChunkParallel splits the group into cache-line-aligned contiguous slices
// and calls fn(offset, entities, a, b, c, d) concurrently across workers.
func (g Group4[A, B, C, D]) EachChunkParallel(workers int, fn func(int, []Entity, []A, []B, []C, []D)) {
	n := int(g.state.size)
	if n == 0 {
		return
	}
	ae, ad, bd, cd, dd := g.a.entities[:n], g.a.dense[:n], g.b.dense[:n], g.c.dense[:n], g.d.dense[:n]
	dispatchRange(g.w.pool, n, workers, func(lo, hi int) {
		fn(lo, ae[lo:hi:hi], ad[lo:hi:hi], bd[lo:hi:hi], cd[lo:hi:hi], dd[lo:hi:hi])
	})
}
