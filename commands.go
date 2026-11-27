package ecs

import (
	"reflect"
	"sync"
)

type cmdQueue interface {
	apply(w *World)
	reset()
}

type setItem[T any] struct {
	e Entity
	v T
}

type setCmdQueue[T any] struct {
	items   []setItem[T]
	hasPtrs bool
}

func (q *setCmdQueue[T]) apply(w *World) {
	if len(q.items) == 0 {
		return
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
}

func (q *removeCmdQueue[T]) apply(w *World) {
	if len(q.entities) == 0 {
		return
	}
	st := w.Storage[T]()
	for _, e := range q.entities {
		st.Remove(e)
	}
	q.entities = q.entities[:0]
}

func (q *removeCmdQueue[T]) reset() {
	q.entities = q.entities[:0]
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
type Commands struct {
	mu       sync.Mutex
	destroys []Entity
	sets     map[reflect.Type]cmdQueue
	setList  []cmdQueue
	removes  map[reflect.Type]cmdQueue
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
	t := reflect.TypeFor[T]()
	c.mu.Lock()
	if c.sets == nil {
		c.sets = make(map[reflect.Type]cmdQueue)
	}
	q, ok := c.sets[t]
	if !ok {
		sq := &setCmdQueue[T]{hasPtrs: hasPointers(t)}
		c.sets[t] = sq
		c.setList = append(c.setList, sq)
		q = sq
	}
	sq := q.(*setCmdQueue[T])
	sq.items = append(sq.items, setItem[T]{e: e, v: value})
	c.pending++
	c.mu.Unlock()
}

// Remove queues detaching component T from e when Apply runs.
func (c *Commands) Remove[T any](e Entity) {
	t := reflect.TypeFor[T]()
	c.mu.Lock()
	if c.removes == nil {
		c.removes = make(map[reflect.Type]cmdQueue)
	}
	q, ok := c.removes[t]
	if !ok {
		rq := &removeCmdQueue[T]{}
		c.removes[t] = rq
		c.remList = append(c.remList, rq)
		q = rq
	}
	rq := q.(*removeCmdQueue[T])
	rq.entities = append(rq.entities, e)
	c.pending++
	c.mu.Unlock()
}

// Apply executes all queued commands against w (Sets, then Removes, then
// Destroys) and clears the buffer while retaining backing capacity for reuse.
// Call Apply from the main goroutine outside parallel passes.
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
