package ecs

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
)

type simPos struct{ X, Y float64 }
type simVel struct{ X, Y float64 }
type simTag struct{}
type simBag struct {
	Name  string
	Items []int32
}
type padded struct {
	A bool
	B int64
	C uint8
}
type simHit struct{ E Entity }
type viewOnly struct{ p *int }

// simWorld exercises every feature that carries hidden state: groups, tied
// multi-component queries, recycled entities, events and commands.
type simWorld struct {
	w      *World
	move   Group2[simPos, simVel]
	bags   Query2[simBag, padded]
	tags   Query2[simTag, simPos]
	hits   *Events[simHit]
	reader *TrackedReader[simHit]
	seen   int
}

func newSimWorld() *simWorld {
	w := NewWorld()
	s := &simWorld{w: w}
	s.move = w.Group2[simPos, simVel]()
	s.bags = w.Query2[simBag, padded]()
	s.tags = w.Query2[simTag, simPos]()
	s.hits = w.Events[simHit]()
	s.reader = s.hits.TrackedReader()
	return s
}

func (s *simWorld) step(tick int) {
	r := rand.New(rand.NewPCG(uint64(tick), 7))
	w := s.w
	for range 6 {
		e := w.NewEntity()
		w.Set(e, simPos{X: r.Float64(), Y: float64(tick)})
		if r.IntN(3) > 0 {
			w.Set(e, simVel{X: r.Float64()})
		}
		if r.IntN(2) > 0 {
			w.Set(e, simBag{Name: fmt.Sprint(tick), Items: []int32{1, 2, int32(tick)}})
			w.Set(e, padded{A: r.IntN(2) == 0, B: int64(tick), C: 3})
		}
		if r.IntN(4) == 0 {
			w.Set(e, simTag{})
		}
	}
	s.move.Each(func(e Entity, p *simPos, v *simVel) {
		p.X += v.X
		if r.IntN(8) == 0 {
			w.Destroy(e)
		}
	})
	s.bags.Each(func(e Entity, b *simBag, p *padded) {
		if len(b.Items) > 0 {
			b.Items[0]++ // in place: must not leak into snapshots
		}
		p.B += int64(r.IntN(5))
		if r.IntN(6) == 0 {
			w.Remove[simBag](e)
			s.hits.Send(simHit{E: e})
		}
	})
	s.tags.Each(func(e Entity, _ *simTag, p *simPos) { p.Y += r.Float64() })
	s.reader.Each(func(h simHit) {
		s.seen++
		if w.Alive(h.E) && r.IntN(2) == 0 {
			w.Destroy(h.E)
		}
	})
	if tick%7 == 0 {
		w.Storage[simBag]().Sort()
	}
	w.FlushEvents()
}

func TestSameStepsSameChecksum(t *testing.T) {
	a, b := newSimWorld(), newSimWorld()
	b.w.Storage[int]() // merely registering an extra type must not matter
	for tick := range 200 {
		a.step(tick)
		b.step(tick)
		if a.w.Checksum() != b.w.Checksum() {
			t.Fatalf("diverged at tick %d", tick)
		}
	}
	if a.w.Storage[simPos]().Len() == 0 || a.seen == 0 {
		t.Fatal("simulation did nothing")
	}
}

func TestRestoreReplaysIdentically(t *testing.T) {
	s := newSimWorld()
	snaps := make([]Snapshot, 120)
	sums := make([]uint64, 120)
	for tick := range snaps {
		s.w.Snapshot(&snaps[tick])
		sums[tick] = s.w.Checksum()
		if got := snaps[tick].Checksum(); got != sums[tick] {
			t.Fatalf("tick %d: snapshot checksum %x, world %x", tick, got, sums[tick])
		}
		s.step(tick)
	}
	for _, from := range []int{100, 3, 50, 0, 119} {
		s.w.Restore(&snaps[from])
		for tick := from; tick < len(snaps); tick++ {
			if got := s.w.Checksum(); got != sums[tick] {
				t.Fatalf("restored at %d, diverged at %d", from, tick)
			}
			s.step(tick)
		}
	}
}

func TestLoadStateOnAnotherWorld(t *testing.T) {
	a, b := newSimWorld(), newSimWorld()
	for tick := range 60 {
		a.step(tick)
	}
	b.step(999) // unrelated contents, to be replaced
	state := a.w.AppendState(nil)
	if err := b.w.LoadState(state); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(state, b.w.AppendState(nil)) {
		t.Fatal("state does not survive a round trip")
	}
	for tick := 60; tick < 160; tick++ {
		a.step(tick)
		b.step(tick)
		if a.w.Checksum() != b.w.Checksum() {
			t.Fatalf("diverged at tick %d", tick)
		}
	}
}

func TestLoadStateRejectsGarbage(t *testing.T) {
	a, b := newSimWorld(), newSimWorld()
	for tick := range 20 {
		a.step(tick)
		b.step(tick)
	}
	state := a.w.AppendState(nil)
	want := b.w.Checksum()
	r := rand.New(rand.NewPCG(1, 2))
	for i := range len(state) {
		if b.w.LoadState(state[:i]) == nil {
			t.Fatalf("accepted state truncated to %d bytes", i)
		}
	}
	if b.w.Checksum() != want {
		t.Fatal("failed load changed the world")
	}
	for range 3000 {
		bad := slices.Clone(state)
		for range 1 + r.IntN(4) {
			bad[r.IntN(len(bad))] = byte(r.Uint32())
		}
		if b.w.LoadState(bad) == nil {
			b.step(1) // whatever was accepted has to be a usable world
		}
	}
	other := NewWorld()
	if other.LoadState(state) == nil {
		t.Fatal("accepted unknown component types")
	}
}

func TestLocalComponentsSurviveRestore(t *testing.T) {
	w := NewWorld()
	w.MarkLocal[viewOnly]()
	n := 5
	old, young := w.NewEntity(), Nil
	w.Set(old, simPos{X: 1})
	before := w.Checksum()
	w.Set(old, viewOnly{&n}) // holds a pointer: would panic if it were hashed
	if w.Checksum() != before {
		t.Fatal("local component changed the checksum")
	}
	var s Snapshot
	w.Snapshot(&s)
	young = w.NewEntity()
	w.Set(young, viewOnly{&n})
	w.Get[simPos](old).X = 9
	w.Restore(&s)
	if w.Get[simPos](old).X != 1 || w.Get[viewOnly](old) == nil {
		t.Fatal("wrong state after restore")
	}
	if w.Alive(young) || w.Storage[viewOnly]().Len() != 1 {
		t.Fatal("local component outlived its entity")
	}
	again := w.NewEntity()
	if w.Has[viewOnly](again) {
		t.Fatal("recycled entity inherited a local component")
	}
	w.Destroy(old)
	if w.Storage[viewOnly]().Len() != 0 {
		t.Fatal("mask bit lost: Destroy missed the local component")
	}
}

func TestPlainReaderDoesNotReplay(t *testing.T) {
	w := NewWorld()
	ev := w.Events[int]()
	plain, tracked := ev.Reader(), ev.TrackedReader()
	var s Snapshot
	w.Snapshot(&s)
	var p, q int
	run := func() {
		ev.Send(1)
		plain.Each(func(int) { p++ })
		tracked.Each(func(int) { q++ })
	}
	run()
	w.Restore(&s)
	run()
	if p != 1 || q != 2 {
		t.Fatalf("plain saw %d, tracked saw %d", p, q)
	}
}

func TestChecksumIgnoresPaddingAndNamesOffenders(t *testing.T) {
	c, err := compileCodec(reflect.TypeFor[padded]())
	if err != nil || c.min != 10 {
		t.Fatalf("padding was encoded: %d bytes, %v", c.min, err)
	}
	w := NewWorld()
	w.Set(w.NewEntity(), map[string]int{})
	defer func() {
		if recover() == nil {
			t.Fatal("no panic for a map component")
		}
	}()
	w.Checksum()
}

func TestParallelCommandsAreDeterministic(t *testing.T) {
	run := func() uint64 {
		w := NewWorld()
		pool := NewPool(8)
		defer pool.Close()
		w.SetPool(pool)
		w.Group2[simPos, simVel]()
		for i := range 40000 {
			w.Set(w.NewEntity(), simPos{X: float64(i)})
		}
		var cmds Commands
		q := w.Query[simPos]()
		for range 3 {
			q.EachChunkParallel(8, func(_ int, es []Entity, ps []simPos) {
				for i, e := range es {
					switch e.index() % 5 {
					case 0:
						cmds.Destroy(e)
					case 1:
						cmds.Set(e, simVel{X: ps[i].X})
					case 2:
						cmds.Set(e, padded{B: int64(e)})
					case 3:
						cmds.Remove[simVel](e)
					}
				}
			})
			cmds.Apply(w)
			for range 2000 {
				w.Set(w.NewEntity(), simPos{})
			}
		}
		return w.Checksum()
	}
	want := run()
	for i := range 8 {
		if got := run(); got != want {
			t.Fatalf("run %d gave %x, want %x", i, got, want)
		}
	}
}

func TestSnapshotRingDoesNotAllocate(t *testing.T) {
	w := NewWorld()
	w.Group2[simPos, simVel]()
	for range 500 {
		e := w.NewEntity()
		w.Set(e, simPos{})
		w.Set(e, simVel{})
	}
	var s Snapshot
	w.Snapshot(&s)
	w.Checksum()
	if n := testing.AllocsPerRun(20, func() { w.Snapshot(&s); w.Restore(&s) }); n != 0 {
		t.Fatalf("snapshot+restore allocates %v times", n)
	}
	for range 50 {
		w.Set(w.NewEntity(), simBag{Items: []int32{1, 2, 3}})
	}
	w.Snapshot(&s)
	if n := testing.AllocsPerRun(20, func() { w.Snapshot(&s) }); n != 0 {
		t.Fatalf("a snapshot of slices allocates %v times", n)
	}
	if n := testing.AllocsPerRun(20, func() { w.Restore(&s) }); n != 50 {
		t.Fatalf("restoring 50 slices allocates %v times", n)
	}
}

type simInv struct {
	Slots [2][]int16
	Names []string
	Nest  []struct{ Path []int32 }
	ByID  map[int][]byte
}

func TestSnapshotsShareNothing(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 3))
	w := NewWorld()
	var es []Entity
	fill := func(v *simInv) {
		v.Slots[0], v.Names, v.Nest, v.ByID = nil, nil, nil, nil
		if r.IntN(4) > 0 {
			v.Slots[0] = make([]int16, r.IntN(5))
			for i := range v.Slots[0] {
				v.Slots[0][i] = int16(r.Int())
			}
			v.Names = []string{fmt.Sprint(r.Int()), "x"}[:r.IntN(3)]
			v.Nest = make([]struct{ Path []int32 }, r.IntN(3))
			for i := range v.Nest {
				v.Nest[i].Path = []int32{r.Int32(), r.Int32()}[:r.IntN(3)]
			}
			v.ByID = map[int][]byte{1: {byte(r.Int())}, r.IntN(9): nil}
		}
		v.Slots[1] = v.Slots[0] // sharing inside the world is fine
	}
	scribble := func() { // change everything in place
		for i := range w.Storage[simInv]().Dense() {
			v := &w.Storage[simInv]().Dense()[i]
			for j := range v.Slots[0] {
				v.Slots[0][j]++
			}
			v.Slots[1] = append(v.Slots[1], 7)
			for j := range v.Names {
				v.Names[j] += "!"
			}
			for j := range v.Nest {
				for k := range v.Nest[j].Path {
					v.Nest[j].Path[k]++
				}
			}
			for k, b := range v.ByID {
				v.ByID[k] = append(b, 1)
				v.ByID[k][0]++
			}
		}
	}
	show := func() string { return fmt.Sprintf("%#v", w.Storage[simInv]().Dense()) }
	snaps := make([]Snapshot, 3)
	want := make([]string, 3)
	for i := range 3000 {
		if r.IntN(3) == 0 && len(es) > 0 {
			k := r.IntN(len(es))
			w.Destroy(es[k])
			es = slices.Delete(es, k, k+1)
		} else if len(es) < 12 {
			es = append(es, w.NewEntity())
			w.Set(es[len(es)-1], simInv{})
		}
		for _, e := range es {
			if r.IntN(2) == 0 {
				fill(w.Get[simInv](e))
			}
		}
		k := i % 3
		w.Snapshot(&snaps[k])
		want[k] = show()
		scribble()
		if k = r.IntN(3); i > 3 && r.IntN(3) == 0 {
			w.Restore(&snaps[k])
			if got := show(); got != want[k] {
				t.Fatalf("restored\n%s\nwant\n%s", got, want[k])
			}
			scribble()
			w.Restore(&snaps[k])
			if got := show(); got != want[k] {
				t.Fatalf("the world wrote into the snapshot:\n%s\nwant\n%s", got, want[k])
			}
			es = append(es[:0], w.Storage[simInv]().Entities()...)
		}
	}
}

func BenchmarkSnapshotRestore(b *testing.B) {
	w := NewWorld()
	w.Group2[simPos, simVel]()
	for range 10000 {
		e := w.NewEntity()
		w.Set(e, simPos{})
		w.Set(e, simVel{})
	}
	var s Snapshot
	b.Run("Snapshot", func(b *testing.B) {
		for b.Loop() {
			w.Snapshot(&s)
		}
	})
	b.Run("Restore", func(b *testing.B) {
		for b.Loop() {
			w.Restore(&s)
		}
	})
	b.Run("Checksum", func(b *testing.B) {
		for b.Loop() {
			w.Checksum()
		}
	})
}
