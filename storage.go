package ecs

import (
	"math/bits"
	"reflect"
	"slices"
)

// none marks an empty slot in a sparse array.
const none = ^uint32(0)

// hasPointers reports whether values of type t contain anything the garbage
// collector traces. Storage asks this once per component type, when the
// storage is created, so clear and remove know whether dropped values must be
// zeroed.
func hasPointers(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Pointer, reflect.UnsafePointer, reflect.String, reflect.Slice,
		reflect.Map, reflect.Chan, reflect.Func, reflect.Interface:
		return true
	case reflect.Array:
		return t.Len() > 0 && hasPointers(t.Elem())
	case reflect.Struct:
		for f := range t.Fields() {
			if hasPointers(f.Type) {
				return true
			}
		}
	}
	// Everything left — bools, all the numeric kinds, uintptr — is opaque bytes.
	return false
}

// storage is the type-erased view of a Storage[T], used by World and Group
// for lifecycle, cleanup, and lock-step packing.
type storage interface {
	drop(index uint32)
	clear()
	denseIndex(index uint32) uint32
	swapDense(i, j uint32)
	storageLen() int
	entityAt(d uint32) Entity
	storageID() uint32
	storageBit() uint64
	ownerGroup() *groupState
	setOwnerGroup(g *groupState)
	typeName() string
	sortRange(lo, hi uint32)
	checkIdentity()

	// Saving and restoring, see snapshot.go.
	stateView
	isLocal() bool
	save(into storageSnap) storageSnap
	load(from storageSnap)
	dropDead()
	decodeState(b []byte, versions []uint32, dead []bool, masks []uint64) (storageSnap, []byte, error)
}

// Storage is a sparse set holding every component of type T in the World.
//
// All component values live in one densely packed slice, so iterating them is
// a linear scan over contiguous memory. The sparse slice maps an entity index
// to its slot in the dense slice, giving O(1) lookup, insert, and remove.
//
// World.Set/Get/Has/Remove look the storage up in the world on every call.
// The equivalent methods here skip that: cache the storage once (via
// World.Storage) and spawn/mutate through it in hot paths.
type Storage[T any] struct {
	w        *World
	sparse   []uint32    // entity index -> dense index, or none
	dense    []T         // packed component values
	entities []Entity    // dense index -> full Entity handle (mirrors dense)
	group    *groupState // non-nil when owned by an owning Group
	bit      uint64      // 1 << id when id < 64, else 0
	id       uint32      // compact per-world component type ID
	hasPtrs  bool        // T holds pointers, so remove/clear must zero dropped values
	identity bool        // true when entities[d].index() == d for all d < len(dense)
	local    bool        // not simulation state, see World.MarkLocal
	ts       *typeState[T]
}

// Len returns the number of components currently stored.
func (s *Storage[T]) Len() int { return len(s.dense) }

// Dense returns the tightly packed slice of component values. Index i belongs
// to Entities()[i]. The slice is invalidated by structural changes (Set of a
// new component, Remove, Destroy, Sort, Clean).
func (s *Storage[T]) Dense() []T { return s.dense }

// Entities returns the tightly packed slice of Entity handles mirroring Dense().
func (s *Storage[T]) Entities() []Entity { return s.entities }

// Reserve ensures the storage has capacity for at least n components without
// reallocating during subsequent Set calls.
func (s *Storage[T]) Reserve(n int) {
	if n <= 0 {
		return
	}
	if cap(s.dense) < n {
		s.dense = slices.Grow(s.dense, n-len(s.dense))
	}
	if cap(s.entities) < n {
		s.entities = slices.Grow(s.entities, n-len(s.entities))
	}
	if cap(s.sparse) < n {
		s.sparse = slices.Grow(s.sparse, n-len(s.sparse))
	}
}

// Set attaches a component to e, replacing any existing one. Equivalent to
// World.Set without the per-call storage lookup.
func (s *Storage[T]) Set(e Entity, value T) {
	if !s.w.Alive(e) {
		return
	}
	s.set(e, value)
}

// Get returns a pointer to e's component, or nil if e is dead or has no such
// component. Equivalent to World.Get without the per-call storage lookup.
//
// A dead entity has no components, so comparing the stored handle with e covers
// both the "alive" and "has it" checks, and keeps Get small enough to inline.
func (s *Storage[T]) Get(e Entity) *T {
	if index := e.index(); index < uint32(len(s.sparse)) {
		if d := int(s.sparse[index]); d < len(s.entities) && s.entities[d] == e {
			return &s.dense[d]
		}
	}
	return nil
}

// Has reports whether e has this component.
func (s *Storage[T]) Has(e Entity) bool { return s.Get(e) != nil }

// Remove detaches e's component, if present.
func (s *Storage[T]) Remove(e Entity) {
	if !s.w.Alive(e) {
		return
	}
	s.removeIndex(e.index())
}

// Sort reorders the dense slice in ascending entity-index order with zero
// allocations. Sorting storages that are queried together makes multi-component
// sparse probes strictly monotonic forward, improving CPU hardware prefetching.
//
// If this storage is owned by a Group, Sort sorts the group prefix in lock-step
// across all storages in the group and then sorts each storage's remaining tail.
func (s *Storage[T]) Sort() {
	if s.group != nil {
		s.group.sort()
		return
	}
	s.sortRange(0, uint32(len(s.dense)))
	s.checkIdentity()
}

// denseIndex returns the dense slot for an entity index, or none.
func (s *Storage[T]) denseIndex(index uint32) uint32 {
	if index >= uint32(len(s.sparse)) {
		return none
	}
	return s.sparse[index]
}

func (s *Storage[T]) get(index uint32) *T {
	d := s.denseIndex(index)
	if d == none {
		return nil
	}
	return &s.dense[d]
}

// growSparse extends sparse to cover index. It at least doubles the length
// (within existing capacity) so ascending inserts don't regrow it one slot at a
// time.
func (s *Storage[T]) growSparse(index uint32) {
	oldLen := len(s.sparse)
	newLen := int(index) + 1
	s.sparse = slices.Grow(s.sparse, newLen-oldLen)
	newLen = max(newLen, min(2*oldLen, cap(s.sparse)))
	s.sparse = s.sparse[:newLen]
	tail := s.sparse[oldLen:]
	for i := range tail {
		tail[i] = none
	}
}

func (s *Storage[T]) set(e Entity, value T) {
	index := e.index()
	if d := s.denseIndex(index); d != none {
		s.dense[d] = value
		return
	}
	if index >= uint32(len(s.sparse)) {
		s.growSparse(index)
	}
	slot := uint32(len(s.dense))
	if index != slot {
		s.identity = false
	}
	s.sparse[index] = slot
	s.dense = append(s.dense, value)
	s.entities = append(s.entities, e)
	if s.bit != 0 {
		s.w.masks[index] |= s.bit
	}
	if s.group != nil {
		s.group.onInsert(index)
	}
}

// swapDense swaps dense slots i and j and updates sparse accordingly.
func (s *Storage[T]) swapDense(i, j uint32) {
	if i == j {
		return
	}
	s.identity = false
	ei, ej := s.entities[i], s.entities[j]
	s.dense[i], s.dense[j] = s.dense[j], s.dense[i]
	s.entities[i], s.entities[j] = ej, ei
	s.sparse[ei.index()] = j
	s.sparse[ej.index()] = i
}

// removeIndex deletes the component by swapping the last dense element into
// its slot, keeping the dense slice packed with no holes.
func (s *Storage[T]) removeIndex(index uint32) {
	if s.bit != 0 {
		s.w.masks[index] &^= s.bit
	}
	s.drop(index)
}

// drop is removeIndex without the component mask update, which Destroy does
// once for all storages.
func (s *Storage[T]) drop(index uint32) {
	d := s.denseIndex(index)
	if d == none {
		return
	}
	if s.group != nil && d < s.group.size {
		s.group.onRemove(d)
		d = s.group.size
	}
	last := uint32(len(s.dense) - 1)
	if d != last {
		s.identity = false
		moved := s.entities[last]
		s.dense[d] = s.dense[last]
		s.entities[d] = moved
		s.sparse[moved.index()] = d
	}
	if s.hasPtrs {
		var zero T
		s.dense[last] = zero
	}
	s.dense = s.dense[:last]
	s.entities = s.entities[:last]
	s.sparse[index] = none
	if last == 0 {
		s.identity = true // empty again, so the next fill can be in order
	}
}

// clear drops every component in one shot, keeping the backing arrays for
// reuse. Truncating sparse to zero length is what makes this O(1) work per
// storage instead of a per-slot reset: denseIndex already reports none for any
// index past the end, and set regrows sparse into the retained capacity.
func (s *Storage[T]) clear() {
	// Dropped values only need zeroing if they hold pointers, in which case the
	// retained dense array would otherwise pin the whole previous scene's heap.
	// A pointer-free component is just stale bytes that the next set overwrites,
	// and skipping the memclr is most of the cost of clearing a big storage.
	if s.hasPtrs {
		clear(s.dense)
	}
	s.dense = s.dense[:0]
	s.entities = s.entities[:0]
	s.sparse = s.sparse[:0]
	s.identity = true
}

// sortRange orders the dense slots [lo, hi) by ascending entity index.
func (s *Storage[T]) sortRange(lo, hi uint32) {
	if s.identity || hi-lo <= 1 {
		return
	}
	// Walking sparse visits entities in ascending index order, so each one found
	// in the range belongs in the next slot: O(len(sparse)), no comparisons.
	if useSparseSort(len(s.sparse), int(hi-lo)) {
		slot := lo
		for idx, d := range s.sparse {
			if d-lo >= hi-lo { // also rejects none
				continue
			}
			if d != slot {
				moved := s.entities[slot]
				s.dense[d], s.dense[slot] = s.dense[slot], s.dense[d]
				s.entities[d], s.entities[slot] = moved, s.entities[d]
				s.sparse[moved.index()] = d
				s.sparse[idx] = slot
			}
			if slot++; slot == hi {
				return
			}
		}
		return
	}
	heapSort(int(hi-lo),
		func(i, j int) bool { return s.entities[lo+uint32(i)].index() < s.entities[lo+uint32(j)].index() },
		func(i, j int) { s.swapDense(lo+uint32(i), lo+uint32(j)) })
}

// useSparseSort reports whether walking a sparse array of the given length
// beats a comparison sort of n elements.
func useSparseSort(sparseLen, n int) bool {
	return sparseLen/n <= 16*bits.Len(uint(n))
}

// heapSort sorts n elements in place with zero allocations.
func heapSort(n int, less func(i, j int) bool, swap func(i, j int)) {
	siftDown := func(root, end int) {
		for {
			child := 2*root + 1
			if child >= end {
				return
			}
			if child+1 < end && less(child, child+1) {
				child++
			}
			if !less(root, child) {
				return
			}
			swap(root, child)
			root = child
		}
	}
	for start := n/2 - 1; start >= 0; start-- {
		siftDown(start, n)
	}
	for end := n - 1; end > 0; end-- {
		swap(0, end)
		siftDown(0, end)
	}
}

// checkIdentity re-detects identity order after a sort. Looking at the last
// element is only enough when the whole storage is sorted, which a grouped
// storage (sorted prefix + sorted tail) need not be.
func (s *Storage[T]) checkIdentity() {
	for d, e := range s.entities {
		if e.index() != uint32(d) {
			return
		}
	}
	s.identity = true
}

func (s *Storage[T]) storageLen() int             { return len(s.dense) }
func (s *Storage[T]) entityAt(d uint32) Entity    { return s.entities[d] }
func (s *Storage[T]) storageID() uint32           { return s.id }
func (s *Storage[T]) storageBit() uint64          { return s.bit }
func (s *Storage[T]) ownerGroup() *groupState     { return s.group }
func (s *Storage[T]) setOwnerGroup(g *groupState) { s.group = g }
func (s *Storage[T]) typeName() string            { return reflect.TypeFor[T]().String() }
