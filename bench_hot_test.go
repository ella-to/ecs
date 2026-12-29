package ecs

import (
	"math/rand/v2"
	"testing"
)

type (
	t0  struct{ V int }
	t1  struct{ V int }
	t2  struct{ V int }
	t3  struct{ V int }
	t4  struct{ V int }
	t5  struct{ V int }
	t6  struct{ V int }
	t7  struct{ V int }
	t8  struct{ V int }
	t9  struct{ V int }
	t10 struct{ V int }
	t11 struct{ V int }
)

// newManyTypesWorld registers 12 component types, t0 first and t11 last, and
// returns an entity holding all of them.
func newManyTypesWorld() (*World, Entity) {
	w := NewWorld()
	e := w.NewEntity()
	w.Set(e, t0{1})
	w.Set(e, t1{1})
	w.Set(e, t2{1})
	w.Set(e, t3{1})
	w.Set(e, t4{1})
	w.Set(e, t5{1})
	w.Set(e, t6{1})
	w.Set(e, t7{1})
	w.Set(e, t8{1})
	w.Set(e, t9{1})
	w.Set(e, t10{1})
	w.Set(e, t11{1})
	return w, e
}

// BenchmarkGet12Types measures World.Get of the first and last registered type
// in a world with 12 component types.
func BenchmarkGet12Types(b *testing.B) {
	w, e := newManyTypesWorld()
	b.Run("first", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if w.Get[t0](e) == nil {
				b.Fatal("missing component")
			}
		}
	})
	b.Run("last", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if w.Get[t11](e) == nil {
				b.Fatal("missing component")
			}
		}
	})
}

// BenchmarkStorageGet measures Storage.Get through a cached storage.
func BenchmarkStorageGet(b *testing.B) {
	w := newBenchWorld(1.0)
	s := w.Storage[pos]()
	e := s.Entities()[benchEntities/2]
	b.ReportAllocs()
	for b.Loop() {
		if s.Get(e) == nil {
			b.Fatal("missing component")
		}
	}
}

// BenchmarkRespawn is a scene reload: Clean, then 100k entities × 2 components
// spawned through cached storages into retained capacity.
func BenchmarkRespawn(b *testing.B) {
	w := newBenchWorld(1.0)
	ps, vs := w.Storage[pos](), w.Storage[vel]()
	b.ReportAllocs()
	for b.Loop() {
		w.Clean()
		for range benchEntities {
			e := w.NewEntity()
			ps.Set(e, pos{X: 1})
			vs.Set(e, vel{X: 1})
		}
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/benchEntities, "ns/entity")
}

// BenchmarkDestroy5 destroys and respawns one entity with 5 components.
func BenchmarkDestroy5(b *testing.B) {
	w := newSceneWorld()
	b.ReportAllocs()
	for b.Loop() {
		e := w.NewEntity()
		w.Set(e, pos{})
		w.Set(e, vel{})
		w.Set(e, acc{})
		w.Set(e, hp{})
		w.Set(e, tag{})
		w.Destroy(e)
	}
}

// moveSystem and physicsSystem call Each the way game systems do. The compiler
// can inline Each and its callback here, but not directly inside a b.Loop body.
//
//go:noinline
func moveSystem(g Group2[pos, vel]) {
	g.Each(func(_ Entity, p *pos, v *vel) {
		p.X += v.X
		p.Y += v.Y
	})
}

//go:noinline
func physicsSystem(g Group3[pos, vel, acc]) {
	g.Each(func(_ Entity, p *pos, v *vel, a *acc) {
		v.X += a.X
		v.Y += a.Y
		p.X += v.X
		p.Y += v.Y
	})
}

func BenchmarkGroup2EachSystem(b *testing.B) {
	g := newChurnedWorld().Group2[pos, vel]()
	b.ReportAllocs()
	for b.Loop() {
		moveSystem(g)
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/benchEntities, "ns/entity")
}

func BenchmarkGroup3EachSystem(b *testing.B) {
	g := newChurnedWorld().Group3[pos, vel, acc]()
	b.ReportAllocs()
	for b.Loop() {
		physicsSystem(g)
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/benchEntities, "ns/entity")
}

func BenchmarkQuery4Churned(b *testing.B) {
	w := newChurnedWorld()
	for _, e := range w.Storage[pos]().Entities() {
		w.Set(e, hp{X: 1})
	}
	q := w.Query4[pos, vel, acc, hp]()
	b.ReportAllocs()
	for b.Loop() {
		q.Each(func(_ Entity, p *pos, v *vel, a *acc, h *hp) {
			v.X += a.X
			p.X += v.X * h.X
		})
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/benchEntities, "ns/entity")
}

// shuffle randomly permutes the dense slots [0, n) of every given storage in
// lock-step.
func shuffle(rng *rand.Rand, n int, storages ...storage) {
	for i := n - 1; i > 0; i-- {
		j := uint32(rng.IntN(i + 1))
		for _, s := range storages {
			s.swapDense(uint32(i), j)
		}
	}
}

func BenchmarkStorageSort(b *testing.B) {
	w := newBenchWorld(1.0)
	s := w.Storage[pos]()
	rng := rand.New(rand.NewPCG(1, 2))
	b.ReportAllocs()
	for b.Loop() {
		b.StopTimer()
		shuffle(rng, benchEntities, s)
		b.StartTimer()
		s.Sort()
	}
}

func BenchmarkGroup2Sort(b *testing.B) {
	w := newBenchWorld(1.0)
	g := w.Group2[pos, vel]()
	rng := rand.New(rand.NewPCG(1, 2))
	b.ReportAllocs()
	for b.Loop() {
		b.StopTimer()
		shuffle(rng, g.Len(), g.a, g.b)
		b.StartTimer()
		g.Sort()
	}
}

// BenchmarkCommands queues and applies 1000 Sets on existing components.
func BenchmarkCommands(b *testing.B) {
	const n = 1000
	w := newBenchWorld(1.0)
	ents := w.Storage[pos]().Entities()[:n]
	var c Commands
	b.ReportAllocs()
	for b.Loop() {
		for _, e := range ents {
			c.Set(e, pos{X: 1})
		}
		c.Apply(w)
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/n, "ns/cmd")
}

// BenchmarkSendWorld measures the World.Send convenience path.
func BenchmarkSendWorld(b *testing.B) {
	const n = 1000
	w := NewWorld()
	b.ReportAllocs()
	for b.Loop() {
		for i := range n {
			w.Send(clicked{N: i})
		}
		w.FlushEvents()
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/n, "ns/event")
}

// BenchmarkScheduleManySystems runs one stage holding more systems than a
// 2-worker pool has workers.
func BenchmarkScheduleManySystems(b *testing.B) {
	w := NewWorld()
	pool := NewPool(2)
	defer pool.Close()
	w.SetPool(pool)
	var sums [8][16]int
	sched := NewSchedule(w)
	for i := range sums {
		sched.Add("sys", func() {
			for k := range 1000 {
				sums[i][0] += k
			}
		}, Reads[pos](w))
	}
	sched.Build()
	b.ReportAllocs()
	for b.Loop() {
		sched.Run()
	}
}
