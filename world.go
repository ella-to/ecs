package ecs

import (
	"math/bits"
	"reflect"
	"slices"
)

// fastSlotCap is the threshold up to which World.Storage scans a tiny inline
// slice of (type, storage) pairs instead of hashing into the Go map. Every
// entry is written once at component registration and never mutated on hit.
const fastSlotCap = 8

type storageSlot struct {
	typ reflect.Type
	st  storage
}

// World owns all entities and their components.
//
// Component access uses Go 1.27 generic methods: the component type is a type
// argument, so there is no interface boxing and no type assertions in user
// code, e.g.
//
//	e := w.NewEntity()
//	w.Set(e, Position{X: 10})
//	pos := w.Get[Position](e)
type World struct {
	versions   []uint32 // current version per entity index
	masks      []uint64 // bitmask of components (IDs 0..63) per entity index
	free       []uint32 // destroyed indices ready for reuse
	slots      []storageSlot
	storages   map[reflect.Type]storage
	list       []storage // same storages as a flat slice, indexed by storage ID
	groups     []*groupState
	events     map[reflect.Type]eventQueue
	eventsList []eventQueue // same queues as a flat slice — FlushEvents iterates this
	pool       *Pool        // optional reusable worker pool for parallel passes
}

// NewWorld creates an empty World.
func NewWorld() *World {
	return &World{
		slots:    make([]storageSlot, 0, fastSlotCap),
		storages: make(map[reflect.Type]storage),
		events:   make(map[reflect.Type]eventQueue),
	}
}

// Reserve ensures the world has entity metadata capacity for at least n
// entities without reallocating during subsequent NewEntity calls.
func (w *World) Reserve(n int) {
	if n <= 0 {
		return
	}
	if cap(w.versions) < n {
		w.versions = slices.Grow(w.versions, n-len(w.versions))
	}
	if cap(w.masks) < n {
		w.masks = slices.Grow(w.masks, n-len(w.masks))
	}
	if cap(w.free) < n {
		w.free = slices.Grow(w.free, n-len(w.free))
	}
}

// SetPool attaches a reusable worker Pool to the world. All parallel query,
// group, and schedule passes on this world will dispatch through p instead of
// spawning fresh goroutines per pass. Passing nil reverts to the default
// per-pass goroutine fan-out.
func (w *World) SetPool(p *Pool) { w.pool = p }

// Pool returns the worker Pool attached to the world, or nil if none is set.
func (w *World) Pool() *Pool { return w.pool }

// NewEntity creates a new entity with no components.
func (w *World) NewEntity() Entity {
	if n := len(w.free); n > 0 {
		index := w.free[n-1]
		w.free = w.free[:n-1]
		return newEntity(index, w.versions[index])
	}
	index := uint32(len(w.versions))
	w.versions = append(w.versions, 1) // versions start at 1 so the zero Entity is never alive
	w.masks = append(w.masks, 0)
	return newEntity(index, 1)
}

// Alive reports whether e still refers to a live entity.
func (w *World) Alive(e Entity) bool {
	index := e.index()
	return index < uint32(len(w.versions)) && w.versions[index] == e.version()
}

// Destroy removes an entity and all of its components. The entity's index is
// recycled, but any Entity handles to it become dead (Alive returns false).
//
// Destroy uses each entity's component bitmask to touch only the storages the
// entity actually belongs to, rather than probing every component type in the
// world.
func (w *World) Destroy(e Entity) {
	if !w.Alive(e) {
		return
	}
	index := e.index()
	m := w.masks[index]
	for m != 0 {
		id := bits.TrailingZeros64(m)
		m &= m - 1
		w.list[id].removeIndex(index)
	}
	if len(w.list) > 64 {
		for _, s := range w.list[64:] {
			s.removeIndex(index)
		}
	}
	w.versions[index]++
	w.free = append(w.free, index)
}

// Clean removes every entity, component, and buffered event from the world,
// leaving it logically as empty as NewWorld but keeping all of its allocated
// memory — the point being to rebuild a scene into arrays that are already the
// right size, with no allocation and no GC churn on the transition.
//
// It is not a loop of Destroy calls: each storage is emptied in one shot
// rather than probed once per entity, so the cost is a pass over the version
// table plus O(1) work per component type, independent of how many components
// each entity had.
//
// Everything systems cache stays valid: the *Storage[T] returned by Storage,
// any Group, and any Query built from the world keep working and observe the
// cleaned state, so systems constructed once at startup survive any number of
// scene transitions.
//
// Every Entity handle taken before the call is dead afterwards (Alive reports
// false), including handles held inside components of the next scene. Buffered
// events are dropped too — otherwise a queue could deliver last scene's events,
// carrying now-dead entities, to the scene that replaces it.
func (w *World) Clean() {
	for _, s := range w.list {
		s.clear()
	}
	for _, g := range w.groups {
		g.size = 0
	}
	for _, q := range w.eventsList {
		q.clear()
	}

	clear(w.masks)

	n := len(w.versions)
	if cap(w.free) < n {
		w.free = make([]uint32, n)
	}
	versions, free := w.versions, w.free[:n]

	// One forward pass over both tables — indexed stores rather than appends, so
	// neither array pays a per-element capacity check.
	//
	// Bumping every version, rather than truncating the table, is what kills the
	// old handles: reusing index 0 at version 1 again would make a stale handle
	// from the previous scene alias a brand new entity. Indices already on the
	// free list get bumped too, which is harmless (they are dead either way) and
	// avoids a membership test to skip them.
	//
	// The free list gets every index, highest first, so NewEntity pops them in
	// ascending order the way a fresh world hands them out — that keeps each
	// storage's entity list sorted, so query probes walk sparse forwards.
	for i := range versions {
		versions[i]++
		free[i] = uint32(n - 1 - i)
	}
	w.free = free
}

// Storage returns the Storage for component type T, creating it on first use.
// Queries and Groups cache these, so the lookup happens once at construction,
// not per call.
//
// Hot paths that Set/Get outside a query (e.g. spawning bursts of entities)
// should cache the returned *Storage[T] and use its methods directly: they do
// the same work as World.Set/Get minus the per-call type lookup.
func (w *World) Storage[T any]() *Storage[T] {
	t := reflect.TypeFor[T]()
	if len(w.list) <= fastSlotCap {
		for i := range w.slots {
			if w.slots[i].typ == t {
				return w.slots[i].st.(*Storage[T])
			}
		}
	} else if s, ok := w.storages[t]; ok {
		return s.(*Storage[T])
	}
	return w.createStorage[T](t)
}

func (w *World) createStorage[T any](t reflect.Type) *Storage[T] {
	id := uint32(len(w.list))
	var bit uint64
	if id < 64 {
		bit = uint64(1) << id
	}
	s := &Storage[T]{
		w:        w,
		id:       id,
		bit:      bit,
		hasPtrs:  hasPointers(t),
		identity: true,
	}
	w.storages[t] = s
	w.list = append(w.list, s)
	if len(w.slots) < fastSlotCap {
		w.slots = append(w.slots, storageSlot{typ: t, st: s})
	}
	return s
}

// Set attaches a component of type T to e, replacing any existing one.
func (w *World) Set[T any](e Entity, value T) {
	if !w.Alive(e) {
		return
	}
	w.Storage[T]().set(e, value)
}

// Get returns a pointer to e's component of type T, or nil if e is dead or
// has no such component. The pointer is valid until the component is removed.
func (w *World) Get[T any](e Entity) *T {
	if !w.Alive(e) {
		return nil
	}
	return w.Storage[T]().get(e.index())
}

// Has reports whether e has a component of type T.
func (w *World) Has[T any](e Entity) bool {
	return w.Get[T](e) != nil
}

// Remove detaches e's component of type T, if present.
func (w *World) Remove[T any](e Entity) {
	if !w.Alive(e) {
		return
	}
	w.Storage[T]().removeIndex(e.index())
}
