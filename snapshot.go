package ecs

import (
	"encoding/binary"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"unsafe"
)

// Snapshot is a saved copy of a World, taken with World.Snapshot and put back
// with World.Restore. The zero value is ready to use, and taking a new snapshot
// into an old one reuses its memory, so a ring of snapshots — one per tick, as
// rollback netcode needs — allocates nothing once warm.
//
// A snapshot captures everything that influences how systems will run from
// here: component values, but also entity versions, the order recycled entities
// are handed out, the iteration order of every storage, and buffered events. A
// world restored from it behaves exactly as the original did from that point.
//
// Slices and maps inside components are copied, so later in-place edits do not
// reach back into the snapshot. Pointers, interfaces, funcs and channels are
// shared with the live world: treat what they refer to as immutable, or keep
// such components out of the simulation with MarkLocal.
type Snapshot struct {
	w        *World
	versions []uint32
	masks    []uint64
	free     []uint32
	stores   []storageSnap // indexed by storage ID; nil where local
	groups   []uint32      // group sizes, indexed like World.groups
	events   []eventSnap   // indexed like World.eventsList; nil where local
	repack   bool          // group sizes are unknown and must be recomputed
}

// stateView is the encodable side of a component store or event queue, live or
// saved.
type stateView interface {
	stateKey() string
	stateEmpty() bool
	appendState(b []byte) []byte
}

type (
	storageSnap interface{ stateView }
	eventSnap   interface{ stateView }
)

// Valid reports whether the snapshot holds a saved world.
func (s *Snapshot) Valid() bool { return s != nil && s.w != nil }

// Get returns the saved T component of e, or nil if e did not exist or had none
// at the time. Treat the value as read-only; it is valid until the snapshot is
// overwritten.
func (s *Snapshot) Get[T any](e Entity) *T {
	if !s.Valid() {
		return nil
	}
	id := s.w.Storage[T]().id
	if int(id) >= len(s.stores) {
		return nil
	}
	c, _ := s.stores[id].(*compSnap[T])
	if c == nil || int(e.index()) >= len(c.sparse) {
		return nil
	}
	if d := c.sparse[e.index()]; d != none && c.entities[d] == e {
		return &c.dense[d]
	}
	return nil
}

// Snapshot saves the world into s, overwriting whatever s held.
func (w *World) Snapshot(s *Snapshot) {
	if s.w != w {
		*s = Snapshot{w: w}
	}
	s.repack = false
	s.versions = append(s.versions[:0], w.versions...)
	s.masks = append(s.masks[:0], w.masks...)
	s.free = append(s.free[:0], w.free...)
	s.groups = s.groups[:0]
	for _, g := range w.groups {
		s.groups = append(s.groups, g.size)
	}
	for len(s.stores) < len(w.list) {
		s.stores = append(s.stores, nil)
	}
	for i, st := range w.list {
		s.stores[i] = st.save(s.stores[i])
	}
	for len(s.events) < len(w.eventsList) {
		s.events = append(s.events, nil)
	}
	for i, q := range w.eventsList {
		s.events[i] = q.save(s.events[i])
	}
}

// Restore puts the world back to the state saved in s, which must have been
// taken from this same world. The snapshot stays valid and can be restored
// again. Cached storages, queries, groups and event queues keep working.
//
// Component types and groups first used after the snapshot was taken are left
// empty. Local components (see MarkLocal) are not rewound: each stays as it is
// if its entity is still alive after the restore, and is dropped otherwise.
func (w *World) Restore(s *Snapshot) {
	if s.w != w {
		panic("ecs: Restore with a snapshot of a different World (or an empty one)")
	}
	w.versions = append(w.versions[:0], s.versions...)
	w.masks = append(w.masks[:0], s.masks...)
	w.free = append(w.free[:0], s.free...)
	for i, st := range w.list {
		if st.isLocal() {
			st.dropDead()
			continue
		}
		var snap storageSnap
		if i < len(s.stores) {
			snap = s.stores[i]
		}
		st.load(snap)
	}
	for i, g := range w.groups {
		if !s.repack && i < len(s.groups) {
			g.size = s.groups[i]
			continue
		}
		// Members already sit at the front of every storage in the same order,
		// unless the group is newer than the snapshot; pack handles both.
		g.size = 0
		g.pack()
	}
	for i, q := range w.eventsList {
		if q.isLocal() {
			continue
		}
		var snap eventSnap
		if i < len(s.events) {
			snap = s.events[i]
		}
		q.load(snap)
	}
}

// MarkLocal excludes component type T from the simulation state: it is ignored
// by Checksum and AppendState and not rewound by Restore. Use it for anything
// that only matters on this machine — sprites, smoothed render positions, sound
// handles — so it can live on simulated entities without causing divergence.
//
// Simulation systems must never read a local component. Local types cannot be
// part of a Group.
func (w *World) MarkLocal[T any]() {
	s := w.Storage[T]()
	if s.group != nil {
		panic(fmt.Sprintf("ecs: component %s is owned by a group and cannot be local", s.typeName()))
	}
	s.local = true
}

// Checksum hashes the whole simulation state. Two worlds that went through the
// same setup and the same sequence of operations have the same checksum on any
// platform, and systems run on them will keep behaving identically; a mismatch
// means they have diverged.
//
// It panics if a component or event type has no canonical encoding (it holds a
// map, pointer, interface, func or channel) and is not marked local.
func (w *World) Checksum() uint64 {
	w.scratch = w.AppendState(w.scratch[:0])
	return hash64(w.scratch)
}

// Checksum returns what World.Checksum would have returned when the snapshot
// was taken.
func (s *Snapshot) Checksum() uint64 {
	if s.w == nil {
		return 0
	}
	s.w.scratch = s.AppendState(s.w.scratch[:0])
	return hash64(s.w.scratch)
}

// AppendState appends a portable encoding of the simulation state to b, for
// LoadState on another machine (a late joiner, or a peer that diverged). It
// panics in the same cases as Checksum.
func (w *World) AppendState(b []byte) []byte {
	views := w.views[:0]
	for _, st := range w.list {
		if !st.isLocal() && !st.stateEmpty() {
			views = append(views, st)
		}
	}
	split := len(views)
	for _, q := range w.eventsList {
		if !q.isLocal() && !q.stateEmpty() {
			views = append(views, q)
		}
	}
	b = appendWorld(b, w.versions, w.free, views[:split], views[split:])
	clear(views)
	w.views = views[:0]
	return b
}

// AppendState is World.AppendState for the saved state.
func (s *Snapshot) AppendState(b []byte) []byte {
	if s.w == nil {
		panic("ecs: AppendState on an empty Snapshot")
	}
	views := s.w.views[:0]
	for _, st := range s.stores {
		if st != nil && !st.stateEmpty() {
			views = append(views, st)
		}
	}
	split := len(views)
	for _, q := range s.events {
		if q != nil && !q.stateEmpty() {
			views = append(views, q)
		}
	}
	b = appendWorld(b, s.versions, s.free, views[:split], views[split:])
	clear(views)
	s.w.views = views[:0]
	return b
}

const stateFormat = 1

func appendWorld(b []byte, versions, free []uint32, comps, events []stateView) []byte {
	// Storage IDs depend on which type this process happened to touch first, so
	// sections are ordered by type name, and empty ones are left out: merely
	// asking for a component type must not change the checksum.
	byKey := func(a, b stateView) int { return strings.Compare(a.stateKey(), b.stateKey()) }
	slices.SortFunc(comps, byKey)
	slices.SortFunc(events, byKey)

	b = append(b, stateFormat)
	b = appendUint32s(b, versions)
	b = appendUint32s(b, free)
	for _, section := range [2][]stateView{comps, events} {
		b = binary.AppendUvarint(b, uint64(len(section)))
		for _, v := range section {
			key := v.stateKey()
			b = binary.AppendUvarint(b, uint64(len(key)))
			b = append(b, key...)
			b = v.appendState(b)
		}
	}
	return b
}

func appendUint32s(b []byte, vs []uint32) []byte {
	b = binary.AppendUvarint(b, uint64(len(vs)))
	for _, v := range vs {
		b = binary.AppendUvarint(b, uint64(v))
	}
	return b
}

func readUint32s(b []byte) ([]uint32, []byte, error) {
	n, b, err := readLen(b, 1)
	if err != nil {
		return nil, nil, err
	}
	out := make([]uint32, n)
	for i := range out {
		v, k := binary.Uvarint(b)
		if k <= 0 || v > uint64(none) {
			return nil, nil, errShortState
		}
		out[i] = uint32(v)
		b = b[k:]
	}
	return out, b, nil
}

// LoadState replaces the simulation state with one produced by AppendState. The
// world must have gone through the same setup: every component and event type in
// the data has to be known here already, which Storage, Query, Group and Events
// calls during construction take care of.
//
// The data is validated before anything is touched; on error the world is
// unchanged.
func (w *World) LoadState(b []byte) error {
	s := &Snapshot{w: w, repack: true}
	if err := s.decode(b); err != nil {
		return err
	}
	w.Restore(s)
	return nil
}

func (s *Snapshot) decode(b []byte) error {
	if len(b) == 0 || b[0] != stateFormat {
		return errors.New("ecs: not a world state, or one from an incompatible version")
	}
	w := s.w
	var err error
	if s.versions, b, err = readUint32s(b[1:]); err != nil {
		return err
	}
	if s.free, b, err = readUint32s(b); err != nil {
		return err
	}
	n := uint32(len(s.versions))
	dead := make([]bool, n)
	for _, v := range s.versions {
		if v == 0 {
			return errors.New("ecs: state holds an invalid entity version")
		}
	}
	for _, i := range s.free {
		if i >= n || dead[i] {
			return errors.New("ecs: state holds an invalid free list")
		}
		dead[i] = true
	}
	s.masks = make([]uint64, n)
	s.stores = make([]storageSnap, len(w.list))
	s.events = make([]eventSnap, len(w.eventsList))

	for section := range 2 {
		var count int
		if count, b, err = readLen(b, 1); err != nil {
			return err
		}
		prev := ""
		for range count {
			var k int
			if k, b, err = readLen(b, 1); err != nil {
				return err
			}
			key := string(b[:k])
			b = b[k:]
			if key <= prev {
				return errors.New("ecs: state sections are out of order")
			}
			prev = key
			if section == 0 {
				i := slices.IndexFunc(w.list, func(st storage) bool { return !st.isLocal() && st.stateKey() == key })
				if i < 0 {
					return fmt.Errorf("ecs: state holds component type %s, unknown to this world", key)
				}
				s.stores[i], b, err = w.list[i].decodeState(b, s.versions, dead, s.masks)
			} else {
				i := slices.IndexFunc(w.eventsList, func(q eventQueue) bool { return !q.isLocal() && q.stateKey() == key })
				if i < 0 {
					return fmt.Errorf("ecs: state holds event type %s, unknown to this world", key)
				}
				s.events[i], b, err = w.eventsList[i].decodeState(b)
			}
			if err != nil {
				return fmt.Errorf("ecs: loading %s: %w", key, err)
			}
		}
	}
	if len(b) != 0 {
		return errors.New("ecs: trailing data after world state")
	}
	return nil
}

// typeState is the per-type machinery shared by a storage (or event queue) and
// its saved copies.
type typeState[T any] struct {
	key    string
	codec  *stateCodec
	err    error
	detach detacher // nil if T holds no slices or maps that copies must not share
	tmp    T
}

func newTypeState[T any](t reflect.Type) *typeState[T] {
	ts := &typeState[T]{key: stateName(t), detach: compileDetacher(t)}
	ts.codec, ts.err = compileCodec(t)
	return ts
}

func (ts *typeState[T]) mustCodec() *stateCodec {
	if ts.err != nil {
		panic(fmt.Sprintf("ecs: %s cannot be part of a checksum or saved state: %v; exclude it with MarkLocal if it is not simulation state", ts.key, ts.err))
	}
	return ts.codec
}

// copyTo makes dst a deep copy of src. reuse says that nobody else can hold on
// to the slices inside dst, so that their memory may be written to.
func (ts *typeState[T]) copyTo(dst, src []T, reuse bool) []T {
	if ts.detach == nil {
		return append(dst[:0], src...)
	}
	old := 0
	if reuse {
		old = min(len(dst), len(src))
	}
	dst = slices.Grow(dst[:old], len(src)-old)[:len(src)]
	for i := range src {
		var from unsafe.Pointer
		if i < old {
			from = unsafe.Pointer(&dst[i])
		}
		ts.tmp = src[i] // not in dst yet: that still has the old slices
		ts.detach(unsafe.Pointer(&ts.tmp), from)
		dst[i] = ts.tmp
	}
	var zero T
	ts.tmp = zero
	return dst
}

func (ts *typeState[T]) appendValues(b []byte, vs []T) []byte {
	c := ts.mustCodec()
	if len(vs) == 0 {
		return b
	}
	return c.appendN(b, unsafe.Pointer(unsafe.SliceData(vs)), len(vs))
}

func (ts *typeState[T]) decodeValues(b []byte, n int) ([]T, []byte, error) {
	if ts.err != nil {
		return nil, nil, ts.err
	}
	if n > 0 && ts.codec.min > 0 && n > len(b)/ts.codec.min {
		return nil, nil, errShortState
	}
	vs := make([]T, n)
	b, err := ts.codec.decodeN(b, unsafe.Pointer(unsafe.SliceData(vs)), n)
	return vs, b, err
}

// compSnap is a saved Storage[T].
type compSnap[T any] struct {
	ts       *typeState[T]
	dense    []T
	entities []Entity
	sparse   []uint32
	identity bool
}

func (c *compSnap[T]) stateKey() string { return c.ts.key }
func (c *compSnap[T]) stateEmpty() bool { return len(c.entities) == 0 }
func (c *compSnap[T]) appendState(b []byte) []byte {
	return appendComp(b, c.ts, c.entities, c.dense, c.identity)
}

func appendComp[T any](b []byte, ts *typeState[T], entities []Entity, dense []T, identity bool) []byte {
	// identity steers which storage a multi-component query iterates when sizes
	// tie, so it is part of the behaviour and has to travel with the data.
	flag := byte(0)
	if identity {
		flag = 1
	}
	b = append(b, flag)
	b = binary.AppendUvarint(b, uint64(len(entities)))
	for _, e := range entities {
		b = binary.AppendUvarint(b, uint64(e.index()))
	}
	return ts.appendValues(b, dense)
}

func (s *Storage[T]) stateKey() string { return s.ts.key }
func (s *Storage[T]) stateEmpty() bool { return len(s.entities) == 0 }
func (s *Storage[T]) isLocal() bool    { return s.local }
func (s *Storage[T]) appendState(b []byte) []byte {
	return appendComp(b, s.ts, s.entities, s.dense, s.identity)
}

func (s *Storage[T]) save(into storageSnap) storageSnap {
	if s.local {
		return nil
	}
	c, _ := into.(*compSnap[T])
	if c == nil {
		c = &compSnap[T]{ts: s.ts}
	}
	if s.hasPtrs && len(c.dense) > len(s.dense) {
		clear(c.dense[len(s.dense):]) // do not pin values the old snapshot held
	}
	c.dense = s.ts.copyTo(c.dense, s.dense, true)
	c.entities = append(c.entities[:0], s.entities...)
	c.sparse = append(c.sparse[:0], s.sparse...)
	c.identity = s.identity
	return c
}

func (s *Storage[T]) load(from storageSnap) {
	c, _ := from.(*compSnap[T])
	if c == nil {
		s.clear()
		return
	}
	if s.hasPtrs && len(s.dense) > len(c.dense) {
		clear(s.dense[len(c.dense):])
	}
	s.dense = s.ts.copyTo(s.dense, c.dense, false)
	s.entities = append(s.entities[:0], c.entities...)
	s.sparse = append(s.sparse[:0], c.sparse...)
	s.identity = c.identity
}

// dropDead fixes up a local storage after the entity table was rewound
// underneath it: components of entities that no longer exist go away, and the
// bits of the surviving ones are put back into the restored masks.
func (s *Storage[T]) dropDead() {
	if s.bit != 0 {
		for i := range s.w.masks {
			s.w.masks[i] &^= s.bit
		}
	}
	for d := len(s.entities) - 1; d >= 0; d-- {
		if e := s.entities[d]; !s.w.Alive(e) {
			last := len(s.dense) - 1
			moved := s.entities[last]
			s.dense[d], s.entities[d] = s.dense[last], moved
			s.sparse[moved.index()] = uint32(d)
			s.sparse[e.index()] = none
			var zero T
			s.dense[last] = zero
			s.dense, s.entities = s.dense[:last], s.entities[:last]
			s.identity = len(s.dense) == 0
		}
	}
	if s.bit != 0 {
		for _, e := range s.entities {
			s.w.masks[e.index()] |= s.bit
		}
	}
}

func (s *Storage[T]) decodeState(b []byte, versions []uint32, dead []bool, masks []uint64) (storageSnap, []byte, error) {
	if len(b) == 0 {
		return nil, nil, errShortState
	}
	identity := b[0] != 0
	n, b, err := readLen(b[1:], 1)
	if err != nil {
		return nil, nil, err
	}
	c := &compSnap[T]{ts: s.ts, entities: make([]Entity, n), identity: identity}
	for d := range n {
		v, k := binary.Uvarint(b)
		if k <= 0 {
			return nil, nil, errShortState
		}
		b = b[k:]
		if v >= uint64(len(versions)) || dead[v] {
			return nil, nil, errors.New("component on an entity that does not exist")
		}
		if identity && v != uint64(d) {
			return nil, nil, errors.New("inconsistent entity order")
		}
		index := uint32(v)
		for uint32(len(c.sparse)) <= index {
			c.sparse = append(c.sparse, none)
		}
		if c.sparse[index] != none {
			return nil, nil, errors.New("entity listed twice")
		}
		c.sparse[index] = uint32(d)
		c.entities[d] = newEntity(index, versions[index])
		masks[index] |= s.bit
	}
	if c.dense, b, err = s.ts.decodeValues(b, n); err != nil {
		return nil, nil, err
	}
	return c, b, nil
}
