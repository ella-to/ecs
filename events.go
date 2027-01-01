package ecs

import (
	"encoding/binary"
	"reflect"
)

// Events is a double-buffered queue of events of type T — the pull-based
// channel between systems that the rest of the library's design implies:
// a producer system Sends events, consumer systems poll them through their
// own EventReader, and nobody holds a reference to anybody else.
//
//	clicks := w.Events[ButtonClicked]()   // in the producer's constructor
//	clicks.Send(ButtonClicked{Button: e}) // during its Update
//
//	reader := w.Events[ButtonClicked]().Reader() // in a consumer's constructor
//	reader.Each(func(ev ButtonClicked) { ... })  // during its Update
//
//	w.FlushEvents() // once per frame, after all systems ran
//
// Lifetime: an event survives until the second FlushEvents after it was
// sent. That two-frame window is what makes the queue order-independent —
// a consumer that runs *before* the producer in the frame still sees the
// event on the next frame, one frame late but never lost. The flip side:
// a reader must poll at least once per frame, or events expire unread.
//
// Each reader tracks its own cursor, so any number of systems can consume
// the same queue independently; reading never removes anything.
//
// Performance: Send is an append into a buffer whose capacity is reused
// after every flush, and reading is a linear walk of a packed slice — in
// steady state nothing allocates, and worlds that never touch events pay
// nothing at all.
//
// Like the rest of the World, an Events queue is not goroutine-safe: do not
// Send or read from inside an EachParallel pass.
type Events[T any] struct {
	front      []T    // events sent since the last flush
	back       []T    // events sent the frame before that
	frontStart uint64 // sequence number of front[0]; back ends here
	hasPtrs    bool   // T holds pointers, so flush/clear must zero dropped events
	local      bool   // not simulation state, see World.MarkLocalEvents
	tracked    []*TrackedReader[T]
	ts         *typeState[T]
}

// eventQueue is the type-erased view of an Events[T], used by the World to
// advance every queue in FlushEvents and to drop them all in Clean.
type eventQueue interface {
	flush()
	clear()

	// Saving and restoring, see snapshot.go.
	stateView
	isLocal() bool
	save(into eventSnap) eventSnap
	load(from eventSnap)
	decodeState(b []byte) (eventSnap, []byte, error)
}

// Send appends an event to the queue. It stays readable until the second
// FlushEvents from now.
func (ev *Events[T]) Send(event T) {
	ev.front = append(ev.front, event)
}

// Reader returns a new independent cursor over the queue. Create one per
// consuming system (at construction, alongside its queries) and store it —
// the cursor is what remembers which events this system has already seen.
// A fresh reader starts before the oldest buffered event, so it also sees
// the up-to-two frames of history still in the queue.
func (ev *Events[T]) Reader() EventReader[T] {
	return EventReader[T]{ev: ev}
}

// flush advances the queue one frame: last frame's events are dropped and
// the events sent since the previous flush become "last frame's". Both
// buffers keep their capacity, so steady-state event traffic never
// allocates.
func (ev *Events[T]) flush() {
	ev.frontStart += uint64(len(ev.front))
	if ev.hasPtrs {
		clear(ev.back) // zero dropped events so anything they point at can be GC'd
	}
	ev.front, ev.back = ev.back[:0], ev.front
}

// clear drops every buffered event at once, keeping both buffers' capacity.
// Sequence numbers advance past the dropped events instead of rewinding, so an
// existing reader — whose cursor may sit anywhere in the discarded range —
// resumes at the next event sent rather than replaying or skipping one.
func (ev *Events[T]) clear() {
	ev.frontStart += uint64(len(ev.front))
	if ev.hasPtrs {
		clear(ev.front) // zero dropped events so anything they point at can be GC'd
		clear(ev.back)
	}
	ev.front = ev.front[:0]
	ev.back = ev.back[:0]
}

// EventReader is one consumer's cursor into an Events[T] queue. Each reader
// advances independently; reading never removes events from the queue.
//
// Store the reader by value in the consuming system and call Each through a
// pointer (methods mutate the cursor).
type EventReader[T any] struct {
	ev   *Events[T]
	next uint64 // sequence number of the first event this reader has not seen
}

// Each calls fn once for every event this reader has not seen yet, oldest
// first, and marks them seen. Events are passed by value: they are shared
// by every reader of the queue, so treat them as immutable messages.
//
// Events sent by fn itself (same type, from inside the callback) are not
// visited by this call — they are picked up by the next Each, which keeps a
// system that reacts to events by sending more from looping forever.
func (r *EventReader[T]) Each(fn func(T)) {
	ev := r.ev
	frontStart := ev.frontStart
	back := ev.back
	front := ev.front
	backStart := frontStart - uint64(len(back))
	next := r.next
	if next < backStart {
		next = backStart // anything older has been flushed away
	}
	if next < frontStart {
		for _, item := range back[next-backStart:] {
			fn(item)
		}
		next = frontStart
	}
	end := frontStart + uint64(len(front))
	if next < end {
		for _, item := range front[next-frontStart:] {
			fn(item)
		}
		next = end
	}
	r.next = next
}

// Clear marks every currently buffered event as seen without visiting it.
func (r *EventReader[T]) Clear() {
	r.next = r.ev.frontStart + uint64(len(r.ev.front))
}

// Events returns the event queue for type T, creating it on first use — the
// event-side twin of Storage. Producers and consumers that name the same
// type get the same queue; that shared type is their only coupling.
//
// Like Storage, the lookup costs a reflection map hit: call it at system
// construction and keep the result, not inside the frame loop.
func (w *World) Events[T any]() *Events[T] {
	for i, q := range w.eventsList {
		if ev, ok := q.(*Events[T]); ok {
			return ev
		}
		if i == fastScan-1 {
			break
		}
	}
	t := reflect.TypeFor[T]()
	if q, ok := w.events[t]; ok {
		return q.(*Events[T])
	}
	q := &Events[T]{hasPtrs: hasPointers(t), ts: newTypeState[T](t)}
	w.events[t] = q
	w.eventsList = append(w.eventsList, q)
	return q
}

// Send appends an event to the world's queue for type T. Convenience twin of
// World.Set: it pays the reflection map lookup per call, so hot producers
// should cache w.Events[T]() and Send on that instead.
func (w *World) Send[T any](event T) {
	w.Events[T]().Send(event)
}

// FlushEvents advances every event queue one frame. Call it exactly once
// per frame, after all systems have run. Events sent during frame N are
// readable for the rest of frame N and all of frame N+1, then dropped.
func (w *World) FlushEvents() {
	for _, q := range w.eventsList {
		q.flush()
	}
}

// MarkLocalEvents excludes event type T from the simulation state, the way
// MarkLocal does for components.
func (w *World) MarkLocalEvents[T any]() { w.Events[T]().local = true }

// TrackedReader is an EventReader whose position is part of the world: it is
// saved by Snapshot, rewound by Restore and included in Checksum and
// AppendState. Systems that are re-run after a Restore need one, otherwise they
// would not see replayed events again.
//
// A plain EventReader is not rewound, which makes it the right choice for sound
// and effects: it stays past the events it has already delivered, so replaying a
// few ticks does not play them twice.
type TrackedReader[T any] struct{ r EventReader[T] }

// TrackedReader registers a new tracked reader. Create readers once, during
// setup and in the same order on every peer: their positions are matched up by
// that order.
func (ev *Events[T]) TrackedReader() *TrackedReader[T] {
	r := &TrackedReader[T]{r: ev.Reader()}
	ev.tracked = append(ev.tracked, r)
	return r
}

// Each works like EventReader.Each.
func (r *TrackedReader[T]) Each(fn func(T)) { r.r.Each(fn) }

// Clear works like EventReader.Clear.
func (r *TrackedReader[T]) Clear() { r.r.Clear() }

// queueSnap is a saved Events[T].
type queueSnap[T any] struct {
	ts          *typeState[T]
	front, back []T
	frontStart  uint64
	cursors     []uint64
}

func (q *queueSnap[T]) stateKey() string { return q.ts.key }
func (q *queueSnap[T]) stateEmpty() bool {
	return q.frontStart == 0 && len(q.front) == 0 && len(q.back) == 0
}
func (q *queueSnap[T]) reset() {
	clear(q.front)
	clear(q.back)
	q.front, q.back, q.cursors, q.frontStart = q.front[:0], q.back[:0], q.cursors[:0], 0
}
func (q *queueSnap[T]) appendState(b []byte) []byte {
	b = binary.AppendUvarint(b, q.frontStart)
	b = binary.AppendUvarint(b, uint64(len(q.back)))
	b = binary.AppendUvarint(b, uint64(len(q.front)))
	b = binary.AppendUvarint(b, uint64(len(q.cursors)))
	for _, c := range q.cursors {
		b = binary.AppendUvarint(b, c)
	}
	b = q.ts.appendValues(b, q.back)
	return q.ts.appendValues(b, q.front)
}

func (ev *Events[T]) stateKey() string { return ev.ts.key }
func (ev *Events[T]) stateEmpty() bool {
	return ev.frontStart == 0 && len(ev.front) == 0 && len(ev.back) == 0
}
func (ev *Events[T]) isLocal() bool { return ev.local }
func (ev *Events[T]) appendState(b []byte) []byte {
	q := queueSnap[T]{ts: ev.ts, front: ev.front, back: ev.back, frontStart: ev.frontStart}
	for _, r := range ev.tracked {
		q.cursors = append(q.cursors, r.r.next)
	}
	return q.appendState(b)
}

func (ev *Events[T]) save(into eventSnap) eventSnap {
	if ev.local {
		return nil
	}
	q, _ := into.(*queueSnap[T])
	if q == nil {
		q = &queueSnap[T]{ts: ev.ts}
	}
	q.reset()
	q.front = ev.ts.copyTo(q.front, ev.front, true)
	q.back = ev.ts.copyTo(q.back, ev.back, true)
	q.frontStart = ev.frontStart
	for _, r := range ev.tracked {
		q.cursors = append(q.cursors, r.r.next)
	}
	return q
}

func (ev *Events[T]) load(from eventSnap) {
	if ev.hasPtrs {
		clear(ev.front)
		clear(ev.back)
	}
	q, _ := from.(*queueSnap[T])
	if q == nil {
		ev.front, ev.back, ev.frontStart = ev.front[:0], ev.back[:0], 0
		for _, r := range ev.tracked {
			r.r.next = 0
		}
		return
	}
	ev.front = ev.ts.copyTo(ev.front, q.front, false)
	ev.back = ev.ts.copyTo(ev.back, q.back, false)
	ev.frontStart = q.frontStart
	for i, r := range ev.tracked {
		r.r.next = 0
		if i < len(q.cursors) {
			r.r.next = q.cursors[i]
		}
	}
}

func (ev *Events[T]) decodeState(b []byte) (eventSnap, []byte, error) {
	var head [4]uint64 // frontStart, len(back), len(front), len(cursors)
	for i := range head {
		v, k := binary.Uvarint(b)
		if k <= 0 || i > 0 && v > uint64(len(b)) {
			return nil, nil, errShortState
		}
		head[i], b = v, b[k:]
	}
	q := &queueSnap[T]{ts: ev.ts, frontStart: head[0]}
	if head[1] > head[0] {
		return nil, nil, errShortState
	}
	for range head[3] {
		v, k := binary.Uvarint(b)
		if k <= 0 {
			return nil, nil, errShortState
		}
		q.cursors, b = append(q.cursors, v), b[k:]
	}
	var err error
	if q.back, b, err = ev.ts.decodeValues(b, int(head[1])); err != nil {
		return nil, nil, err
	}
	if q.front, b, err = ev.ts.decodeValues(b, int(head[2])); err != nil {
		return nil, nil, err
	}
	return q, b, nil
}
