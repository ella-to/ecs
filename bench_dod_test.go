package ecs

import (
	"math/rand/v2"
	"testing"
)

// newChurnedWorld builds 100k entities with pos, vel, acc and then scrambles
// their dense slices with realistic random destroy/respawn and component churn
// so sparse probes jump randomly across memory.
func newChurnedWorld() *World {
	w := NewWorld()
	w.Reserve(benchEntities)
	ps := w.Storage[pos]()
	vs := w.Storage[vel]()
	as := w.Storage[acc]()
	ps.Reserve(benchEntities)
	vs.Reserve(benchEntities)
	as.Reserve(benchEntities)

	ents := make([]Entity, benchEntities)
	for i := range benchEntities {
		e := w.NewEntity()
		ents[i] = e
		ps.Set(e, pos{X: float64(i)})
		vs.Set(e, vel{X: 1, Y: 1})
		as.Set(e, acc{X: 0.1, Y: 0.1})
	}
	rng := rand.New(rand.NewPCG(7, 13))
	// Independently remove/re-add vel and acc in random order to desync dense arrays.
	for range benchEntities / 2 {
		i := rng.IntN(benchEntities)
		vs.Remove(ents[i])
		vs.Set(ents[i], vel{X: 1, Y: 1})
		j := rng.IntN(benchEntities)
		as.Remove(ents[j])
		as.Set(ents[j], acc{X: 0.1, Y: 0.1})
	}
	return w
}

// BenchmarkQuery2Churned measures Query2.Each after dense arrays are desynced.
func BenchmarkQuery2Churned(b *testing.B) {
	w := newChurnedWorld()
	q := w.Query2[pos, vel]()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		q.Each(func(_ Entity, p *pos, v *vel) {
			p.X += v.X
			p.Y += v.Y
		})
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/benchEntities, "ns/entity")
}

// BenchmarkQuery2ChurnedAfterSort measures Query2.Each after calling Storage.Sort.
func BenchmarkQuery2ChurnedAfterSort(b *testing.B) {
	w := newChurnedWorld()
	w.Storage[pos]().Sort()
	w.Storage[vel]().Sort()
	q := w.Query2[pos, vel]()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		q.Each(func(_ Entity, p *pos, v *vel) {
			p.X += v.X
			p.Y += v.Y
		})
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/benchEntities, "ns/entity")
}

// BenchmarkGroup2Each measures Group2.Each (inlined lock-step loop) after churn.
func BenchmarkGroup2Each(b *testing.B) {
	w := newChurnedWorld()
	g := w.Group2[pos, vel]()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		g.Each(func(_ Entity, p *pos, v *vel) {
			p.X += v.X
			p.Y += v.Y
		})
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/benchEntities, "ns/entity")
}

// BenchmarkGroup2Slices measures raw lock-step SoA slices from Group2.Slices.
func BenchmarkGroup2Slices(b *testing.B) {
	w := newChurnedWorld()
	g := w.Group2[pos, vel]()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, ps, vs := g.Slices()
		for i := range ps {
			ps[i].X += vs[i].X
			ps[i].Y += vs[i].Y
		}
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/benchEntities, "ns/entity")
}

// BenchmarkGroup2ChunkParallel measures multicore Group2.EachChunkParallel with Pool.
func BenchmarkGroup2ChunkParallel(b *testing.B) {
	w := newChurnedWorld()
	pool := NewPool(0)
	defer pool.Close()
	w.SetPool(pool)
	g := w.Group2[pos, vel]()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		g.EachChunkParallel(0, func(_ int, _ []Entity, ps []pos, vs []vel) {
			for i := range ps {
				ps[i].X += vs[i].X
				ps[i].Y += vs[i].Y
			}
		})
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/benchEntities, "ns/entity")
}

// BenchmarkQuery3Churned measures Query3.Each on a churned world.
func BenchmarkQuery3Churned(b *testing.B) {
	w := newChurnedWorld()
	q := w.Query3[pos, vel, acc]()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		q.Each(func(_ Entity, p *pos, v *vel, a *acc) {
			v.X += a.X
			v.Y += a.Y
			p.X += v.X
			p.Y += v.Y
		})
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/benchEntities, "ns/entity")
}

// BenchmarkGroup3Slices measures Group3.Slices on a churned world.
func BenchmarkGroup3Slices(b *testing.B) {
	w := newChurnedWorld()
	g := w.Group3[pos, vel, acc]()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, ps, vs, as := g.Slices()
		for i := range ps {
			vs[i].X += as[i].X
			vs[i].Y += as[i].Y
			ps[i].X += vs[i].X
			ps[i].Y += vs[i].Y
		}
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/benchEntities, "ns/entity")
}

// BenchmarkGroup3ChunkParallel measures multicore Group3.EachChunkParallel with Pool.
func BenchmarkGroup3ChunkParallel(b *testing.B) {
	w := newChurnedWorld()
	pool := NewPool(0)
	defer pool.Close()
	w.SetPool(pool)
	g := w.Group3[pos, vel, acc]()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		g.EachChunkParallel(0, func(_ int, _ []Entity, ps []pos, vs []vel, as []acc) {
			for i := range ps {
				vs[i].X += as[i].X
				vs[i].Y += as[i].Y
				ps[i].X += vs[i].X
				ps[i].Y += vs[i].Y
			}
		})
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/benchEntities, "ns/entity")
}

// BenchmarkQuery2ParallelNoPool vs WithPool measures persistent Pool overhead reduction.
func BenchmarkQuery2ParallelNoPool(b *testing.B) {
	w := newBenchWorld(1.0)
	q := w.Query2[pos, vel]()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		q.EachParallel(0, func(_ int, _ Entity, p *pos, v *vel) {
			p.X += v.X
			p.Y += v.Y
		})
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/benchEntities, "ns/entity")
}

func BenchmarkQuery2ParallelWithPool(b *testing.B) {
	w := newBenchWorld(1.0)
	pool := NewPool(0)
	defer pool.Close()
	w.SetPool(pool)
	q := w.Query2[pos, vel]()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		q.EachParallel(0, func(_ int, _ Entity, p *pos, v *vel) {
			p.X += v.X
			p.Y += v.Y
		})
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/benchEntities, "ns/entity")
}

// BenchmarkScheduleParallelSystems runs 4 independent systems concurrently vs serially.
func BenchmarkScheduleParallelSystems(b *testing.B) {
	w := newBenchWorld(1.0)
	pool := NewPool(0)
	defer pool.Close()
	w.SetPool(pool)

	for i := range benchEntities {
		e := Entity(uint64(i) | 1<<32)
		w.Set(e, acc{X: 0.1, Y: 0.1})
		w.Set(e, hp{X: 100})
		w.Set(e, tag{X: 1})
	}

	gPV := w.Group2[pos, vel]()
	qAcc := w.Query[acc]()
	qHP := w.Query[hp]()
	qTag := w.Query[tag]()

	sched := NewSchedule(w)
	sched.Add("move", func() {
		_, ps, vs := gPV.Slices()
		for i := range ps {
			ps[i].X += vs[i].X
			ps[i].Y += vs[i].Y
		}
	}, Writes[pos](w), Reads[vel](w))
	sched.Add("acc", func() {
		qAcc.EachChunk(0, func(_ []Entity, as []acc) {
			for i := range as {
				as[i].X *= 0.99
				as[i].Y *= 0.99
			}
		})
	}, Writes[acc](w))
	sched.Add("hp", func() {
		qHP.EachChunk(0, func(_ []Entity, hs []hp) {
			for i := range hs {
				hs[i].X += 0.01
			}
		})
	}, Writes[hp](w))
	sched.Add("tag", func() {
		qTag.EachChunk(0, func(_ []Entity, ts []tag) {
			for i := range ts {
				ts[i].X += 0.5
			}
		})
	}, Writes[tag](w))
	sched.Build()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		sched.Run()
	}
}
