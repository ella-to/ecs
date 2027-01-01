package ecs

import (
	"cmp"
	"reflect"
	"slices"
	"strings"
	"sync"
)

type cmdQueue interface {
	apply(w *World)
	reset()
	stateKey() string
}

// insertQueue keeps queues ordered by type name. Which type a parallel pass
// happens to touch first is up to the OS scheduler, and the order types are
// applied in decides where a Group places an entity.
func insertQueue(list []cmdQueue, q cmdQueue) []cmdQueue {
	i, _ := slices.BinarySearchFunc(list, q.stateKey(), func(a cmdQueue, key string) int {
		return strings.Compare(a.stateKey(), key)
	})
	return slices.Insert(list, i, q)
}

func compareEntity(a, b Entity) int {
	return cmp.Or(cmp.Compare(a.index(), b.index()), cmp.Compare(a.version(), b.version()))
}

func sortEntities(es []Entity) {
	if !slices.IsSortedFunc(es, compareEntity) {
		slices.SortFunc(es, compareEntity)
	}
}

type setItem[T any] struct {
	e Entity
	v T
}

type setCmdQueue[T any] struct {
	items   []setItem[T]
	hasPtrs bool
	key     string
}

func (q *setCmdQueue[T]) stateKey() string { return q.key }

func (q *setCmdQueue[T]) apply(w *World) {
	if len(q.items) == 0 {
		return
	}
	byEntity := func(a, b setItem[T]) int { return compareEntity(a.e, b.e) }
	if !slices.IsSortedFunc(q.items, byEntity) {
		slices.SortStableFunc(q.items, byEntity) // stable: the last Set on an entity wins
	}
	st := w.Storage[T]()
	for i := range q.items {
		st.Set(q.items[i].e, q.items[i].v)
	}
	q.reset()
}

func (q *setCmdQueue[T]) reset() {
	if q.hasPtrs {
		clear(q.items)
	}
	q.items = q.items[:0]
}

type removeCmdQueue[T any] struct {
	entities []Entity
	key      string
}

func (q *removeCmdQueue[T]) stateKey() string { return q.key }

func (q *removeCmdQueue[T]) apply(w *World) {
	if len(q.entities) == 0 {
		return
	}
	sortEntities(q.entities)
	st := w.Storage[T]()
	for _, e := range q.entities {
		st.Remove(e)
	}
	q.entities = q.entities[:0]
}

func (q *removeCmdQueue[T]) reset() {
	q.entities = q.entities[:0]
}

// findQueue returns the queue of concrete type *Q in list, or nil. A scan of
// pointer compares beats a map for the handful of types a buffer sees.
func findQueue[Q any](list []cmdQueue) *Q {
	for _, q := range list {
		if v, ok := any(q).(*Q); ok {
			return v
		}
	}
	return nil
}

// Commands buffers structural world mutations (Set, Remove, Destroy) so
// parallel passes (EachParallel, EachChunkParallel, or parallel Schedule
// systems) can record changes safely and apply them at a synchronization point
// via Apply.
//
// Commands is goroutine-safe and reuses its internal slice capacity across
// frames so steady-state usage allocates nothing. For hot parallel loops,
// prefer collecting a worker-local slice and flushing once via DestroyBatch
// instead of calling Destroy per entity.
//
// Apply is deterministic: commands are applied in entity order, so the result
// does not depend on how the workers that recorded them were scheduled. The one
// thing that stays up to chance is two workers setting the same component of
// the same entity in one pass; that is a conflict in the calling code.
type Commands struct {
	mu       sync.Mutex
	destroys []Entity
	setList  []cmdQueue
	remList  []cmdQueue
	pending  int
}

// Len returns the number of queued commands waiting to be applied.
func (c *Commands) Len() int {
	c.mu.Lock()
	n := c.pending
	c.mu.Unlock()
	return n
}

// Destroy queues e to be destroyed when Apply runs.
func (c *Commands) Destroy(e Entity) {
	c.mu.Lock()
	c.destroys = append(c.destroys, e)
	c.pending++
	c.mu.Unlock()
}

// DestroyBatch queues a slice of entities to be destroyed under a single lock
// acquisition — ideal for flushing a worker-local slice at the end of a
// parallel chunk.
func (c *Commands) DestroyBatch(entities []Entity) {
	if len(entities) == 0 {
		return
	}
	c.mu.Lock()
	c.destroys = append(c.destroys, entities...)
	c.pending += len(entities)
	c.mu.Unlock()
}

// Set queues attaching or replacing component T on e when Apply runs.
func (c *Commands) Set[T any](e Entity, value T) {
	c.mu.Lock()
	sq := findQueue[setCmdQueue[T]](c.setList)
	if sq == nil {
		t := reflect.TypeFor[T]()
		sq = &setCmdQueue[T]{hasPtrs: hasPointers(t), key: stateName(t)}
		c.setList = insertQueue(c.setList, sq)
	}
	sq.items = append(sq.items, setItem[T]{e: e, v: value})
	c.pending++
	c.mu.Unlock()
}

// Remove queues detaching component T from e when Apply runs.
func (c *Commands) Remove[T any](e Entity) {
	c.mu.Lock()
	rq := findQueue[removeCmdQueue[T]](c.remList)
	if rq == nil {
		rq = &removeCmdQueue[T]{key: stateName(reflect.TypeFor[T]())}
		c.remList = insertQueue(c.remList, rq)
	}
	rq.entities = append(rq.entities, e)
	c.pending++
	c.mu.Unlock()
}

// Apply executes all queued commands against w (Sets, then Removes, then
// Destroys, each in ascending entity order) and clears the buffer while
// retaining backing capacity for reuse. Call Apply from the main goroutine
// outside parallel passes.
func (c *Commands) Apply(w *World) {
	c.mu.Lock()
	if c.pending == 0 {
		c.mu.Unlock()
		return
	}
	for _, q := range c.setList {
		q.apply(w)
	}
	for _, q := range c.remList {
		q.apply(w)
	}
	sortEntities(c.destroys)
	for _, e := range c.destroys {
		w.Destroy(e)
	}
	c.destroys = c.destroys[:0]
	c.pending = 0
	c.mu.Unlock()
}

// Reset discards all queued commands without applying them, keeping backing
// capacity for reuse.
func (c *Commands) Reset() {
	c.mu.Lock()
	if c.pending == 0 {
		c.mu.Unlock()
		return
	}
	for _, q := range c.setList {
		q.reset()
	}
	for _, q := range c.remList {
		q.reset()
	}
	c.destroys = c.destroys[:0]
	c.pending = 0
	c.mu.Unlock()
}
