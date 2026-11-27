package ecs

import (
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
)

func TestGroup2LifecycleAndLockStep(t *testing.T) {
	w := NewWorld()

	// Pre-populate mixed entities before creating the group.
	both1 := w.NewEntity()
	w.Set(both1, pos{X: 1, Y: 10})
	w.Set(both1, vel{X: 100, Y: 1000})

	posOnly := w.NewEntity()
	w.Set(posOnly, pos{X: 2})

	velOnly := w.NewEntity()
	w.Set(velOnly, vel{X: 200})

	both2 := w.NewEntity()
	w.Set(both2, pos{X: 3, Y: 30})
	w.Set(both2, vel{X: 300, Y: 3000})

	g := w.Group2[pos, vel]()
	if g.Len() != 2 {
		t.Fatalf("initial Group2.Len() = %d, want 2", g.Len())
	}

	// Idempotent creation (including reversed type order).
	gSame := w.Group2[pos, vel]()
	gRev := w.Group2[vel, pos]()
	if gSame.state != g.state || gRev.state != g.state {
		t.Fatal("Group2 did not reuse existing groupState")
	}

	// Promoting posOnly by adding vel brings it into the group.
	w.Set(posOnly, vel{X: 200, Y: 2000})
	if g.Len() != 3 {
		t.Fatalf("Group2.Len() after promotion = %d, want 3", g.Len())
	}

	// Overwriting an existing component does not change membership.
	w.Set(posOnly, pos{X: 22, Y: 220})
	if g.Len() != 3 {
		t.Fatalf("Group2.Len() after overwrite = %d, want 3", g.Len())
	}

	// Removing vel demotes posOnly out of the group while keeping pos.
	w.Remove[vel](posOnly)
	if g.Len() != 2 {
		t.Fatalf("Group2.Len() after Remove = %d, want 2", g.Len())
	}
	if p := w.Get[pos](posOnly); p == nil || p.X != 22 {
		t.Fatalf("posOnly lost pos after vel removal: %v", p)
	}

	// Verify lock-step slices match World.Get.
	ents, ps, vs := g.Slices()
	if len(ents) != 2 || len(ps) != 2 || len(vs) != 2 {
		t.Fatalf("Slices lengths = (%d, %d, %d), want (2, 2, 2)", len(ents), len(ps), len(vs))
	}
	for i, e := range ents {
		if *w.Get[pos](e) != ps[i] || *w.Get[vel](e) != vs[i] {
			t.Fatalf("lock-step mismatch at %d for entity %v", i, e)
		}
	}

	// Destroying the current entity inside Group2.Each is safe.
	visited := 0
	g.Each(func(e Entity, _ *pos, _ *vel) {
		visited++
		w.Destroy(e)
	})
	if visited != 2 || g.Len() != 0 {
		t.Fatalf("after destroying all in Each: visited=%d len=%d, want 2 and 0", visited, g.Len())
	}
}

func TestGroup2HeavyChurnInvariants(t *testing.T) {
	w := NewWorld()
	g := w.Group2[pos, vel]()
	q := w.Query2[pos, vel]()

	rng := rand.New(rand.NewPCG(42, 99))
	live := make([]Entity, 0, 500)
	wantPos := make(map[Entity]pos)
	wantVel := make(map[Entity]vel)

	for step := range 2000 {
		op := rng.IntN(5)
		switch {
		case op == 0 || len(live) < 50:
			e := w.NewEntity()
			live = append(live, e)
			if rng.IntN(10) < 7 {
				p := pos{X: float64(step), Y: float64(e.index())}
				w.Set(e, p)
				wantPos[e] = p
			}
			if rng.IntN(10) < 7 {
				v := vel{X: float64(-step), Y: float64(e.index())}
				w.Set(e, v)
				wantVel[e] = v
			}
		case op == 1:
			i := rng.IntN(len(live))
			e := live[i]
			p := pos{X: float64(step), Y: 1}
			w.Set(e, p)
			wantPos[e] = p
		case op == 2:
			i := rng.IntN(len(live))
			e := live[i]
			v := vel{X: float64(step), Y: 2}
			w.Set(e, v)
			wantVel[e] = v
		case op == 3:
			i := rng.IntN(len(live))
			e := live[i]
			if rng.IntN(2) == 0 {
				w.Remove[pos](e)
				delete(wantPos, e)
			} else {
				w.Remove[vel](e)
				delete(wantVel, e)
			}
		case op == 4:
			i := rng.IntN(len(live))
			e := live[i]
			w.Destroy(e)
			delete(wantPos, e)
			delete(wantVel, e)
			live[i] = live[len(live)-1]
			live = live[:len(live)-1]
		}
	}

	// Count expected intersection.
	wantBoth := 0
	for e := range wantPos {
		if _, ok := wantVel[e]; ok {
			wantBoth++
		}
	}
	if g.Len() != wantBoth {
		t.Fatalf("after churn: Group2.Len() = %d, want %d", g.Len(), wantBoth)
	}

	// Verify Slices lock-step invariant.
	ents, ps, vs := g.Slices()
	seen := make(map[Entity]bool, wantBoth)
	for i, e := range ents {
		if g.a.entities[i] != g.b.entities[i] {
			t.Fatalf("lock-step broken at %d: %v != %v", i, g.a.entities[i], g.b.entities[i])
		}
		if ps[i] != wantPos[e] || vs[i] != wantVel[e] {
			t.Fatalf("data mismatch at %d: got (%v, %v), want (%v, %v)", i, ps[i], vs[i], wantPos[e], wantVel[e])
		}
		seen[e] = true
	}
	if len(seen) != wantBoth {
		t.Fatalf("distinct entities in Slices = %d, want %d", len(seen), wantBoth)
	}

	// Verify Query2 matches exact same set through aligned fast path.
	qCount := 0
	q.Each(func(e Entity, p *pos, v *vel) {
		qCount++
		if !seen[e] || *p != wantPos[e] || *v != wantVel[e] {
			t.Fatalf("Query2 mismatch for %v", e)
		}
	})
	if qCount != wantBoth {
		t.Fatalf("Query2 visited %d, want %d", qCount, wantBoth)
	}

	// Sort must keep group lock-step intact and sort ascending.
	g.Sort()
	ents, ps, vs = g.Slices()
	for i := range ents {
		if i > 0 && ents[i-1].index() >= ents[i].index() {
			t.Fatalf("Group2.Sort not strictly ascending at %d: %d >= %d", i, ents[i-1].index(), ents[i].index())
		}
		if g.a.entities[i] != g.b.entities[i] {
			t.Fatalf("Group2.Sort broke lock-step at %d", i)
		}
		if ps[i] != wantPos[ents[i]] || vs[i] != wantVel[ents[i]] {
			t.Fatalf("Group2.Sort corrupted data at %d", i)
		}
	}

	// Clean resets group and keeps it usable.
	w.Clean()
	if g.Len() != 0 {
		t.Fatalf("Group2.Len() after Clean = %d, want 0", g.Len())
	}
	e := w.NewEntity()
	w.Set(e, pos{X: 7})
	w.Set(e, vel{X: 8})
	if g.Len() != 1 {
		t.Fatalf("Group2.Len() after respawn = %d, want 1", g.Len())
	}
}

func TestGroupConflictPanics(t *testing.T) {
	w := NewWorld()
	_ = w.Group2[pos, vel]()

	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic when registering overlapping owning group")
			}
		}()
		_ = w.Group2[pos, acc]()
	}()

	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic for duplicate component type in group")
			}
		}()
		w2 := NewWorld()
		_ = w2.Group2[pos, pos]()
	}()
}

func TestGroup3AndGroup4ChunksAndParallel(t *testing.T) {
	w := NewWorld()
	pool := NewPool(4)
	defer pool.Close()
	w.SetPool(pool)

	g3 := w.Group3[pos, vel, acc]()
	const n = 10_000
	for i := range n {
		e := w.NewEntity()
		w.Set(e, pos{X: float64(i)})
		w.Set(e, vel{X: 2})
		if i%2 == 0 {
			w.Set(e, acc{X: 3})
		}
	}
	if g3.Len() != n/2 {
		t.Fatalf("Group3.Len() = %d, want %d", g3.Len(), n/2)
	}

	// EachChunk
	chunkTotal := 0
	g3.EachChunk(256, func(ents []Entity, ps []pos, vs []vel, as []acc) {
		if len(ents) != len(ps) || len(ps) != len(vs) || len(vs) != len(as) {
			t.Fatalf("mismatched chunk lengths")
		}
		for i := range ps {
			ps[i].Y = vs[i].X + as[i].X
			chunkTotal++
		}
	})
	if chunkTotal != n/2 {
		t.Fatalf("EachChunk visited %d, want %d", chunkTotal, n/2)
	}

	// EachChunkParallel
	var parCount atomic.Int64
	g3.EachChunkParallel(0, func(offset int, ents []Entity, ps []pos, vs []vel, as []acc) {
		for i := range ps {
			if ps[i].Y != 5 {
				t.Errorf("slot %d: Y=%v, want 5", offset+i, ps[i].Y)
			}
			ps[i].Y = float64(offset + i)
		}
		parCount.Add(int64(len(ps)))
	})
	if parCount.Load() != n/2 {
		t.Fatalf("EachChunkParallel visited %d, want %d", parCount.Load(), n/2)
	}

	// Group4 on a fresh world.
	w4 := NewWorld()
	w4.SetPool(pool)
	g4 := w4.Group4[pos, vel, acc, hp]()
	for i := range 6000 {
		e := w4.NewEntity()
		w4.Set(e, pos{X: float64(i)})
		w4.Set(e, vel{X: 1})
		w4.Set(e, acc{X: 2})
		w4.Set(e, hp{X: 3})
	}
	if g4.Len() != 6000 {
		t.Fatalf("Group4.Len() = %d, want 6000", g4.Len())
	}
	g4.EachChunkParallel(4, func(_ int, _ []Entity, ps []pos, vs []vel, as []acc, hs []hp) {
		for i := range ps {
			ps[i].Y = vs[i].X + as[i].X + hs[i].X
		}
	})
	g4.Each(func(_ Entity, p *pos, _ *vel, _ *acc, _ *hp) {
		if p.Y != 6 {
			t.Fatalf("Group4 data mismatch: %v", p.Y)
		}
	})
}

func TestStorageSortAndReserve(t *testing.T) {
	// AllocsPerRun executes fn once to warm up plus once to measure, so reserve
	// for 4000 entities on a cold world and verify zero reallocations.
	w := NewWorld()
	w.Reserve(4000)
	ps := w.Storage[pos]()
	ps.Reserve(4000)

	allocs := testing.AllocsPerRun(1, func() {
		for i := range 2000 {
			e := w.NewEntity()
			ps.Set(e, pos{X: float64(i)})
		}
	})
	if allocs != 0 {
		t.Fatalf("spawn after Reserve allocated %.0f times, want 0", allocs)
	}

	// Scramble via deletes + respawns.
	ents := make([]Entity, len(ps.Entities()))
	copy(ents, ps.Entities())
	for i := 0; i < len(ents); i += 3 {
		w.Destroy(ents[i])
	}
	for i := range 300 {
		e := w.NewEntity()
		ps.Set(e, pos{X: float64(10_000 + i)})
	}

	// Record expected values before Sort.
	want := make(map[Entity]pos, ps.Len())
	for i, e := range ps.Entities() {
		want[e] = ps.Dense()[i]
	}

	ps.Sort()
	if ps.Len() != len(want) {
		t.Fatalf("Len after Sort = %d, want %d", ps.Len(), len(want))
	}
	for i, e := range ps.Entities() {
		if i > 0 && ps.Entities()[i-1].index() >= e.index() {
			t.Fatalf("Sort did not produce ascending order at %d", i)
		}
		if ps.Dense()[i] != want[e] {
			t.Fatalf("Sort corrupted value for %v", e)
		}
		if got := ps.Get(e); got == nil || *got != want[e] {
			t.Fatalf("sparse broken after Sort for %v", e)
		}
	}

	// Sparse-storage heapsort path (len(sparse) > 4*len(dense)).
	w2 := NewWorld()
	for range 1000 {
		w2.NewEntity()
	}
	eHigh := w2.NewEntity()
	eLow := w2.NewEntity()
	w2.Set(eHigh, vel{X: 1})
	w2.Set(eLow, vel{X: 2})
	vs := w2.Storage[vel]()
	vs.swapDense(0, 1) // reverse them
	vs.Sort()
	if vs.Entities()[0].index() >= vs.Entities()[1].index() {
		t.Fatal("sparse heapsort path failed")
	}
	if vs.Get(eHigh).X != 1 || vs.Get(eLow).X != 2 {
		t.Fatal("sparse heapsort corrupted component data")
	}
}

func TestQueryEachChunkAndParallel(t *testing.T) {
	w := NewWorld()
	pool := NewPool(4)
	defer pool.Close()
	w.SetPool(pool)

	const n = 12_000
	for i := range n {
		e := w.NewEntity()
		w.Set(e, pos{X: float64(i)})
	}

	q := w.Query[pos]()
	var sum float64
	q.EachChunk(512, func(_ []Entity, ps []pos) {
		for i := range ps {
			sum += ps[i].X
		}
	})
	wantSum := float64(n*(n-1)) / 2
	if sum != wantSum {
		t.Fatalf("EachChunk sum = %v, want %v", sum, wantSum)
	}

	q.EachChunkParallel(0, func(offset int, _ []Entity, ps []pos) {
		for i := range ps {
			ps[i].Y = float64(offset + i)
		}
	})
	q.Each(func(_ Entity, p *pos) {
		if p.Y != p.X {
			t.Fatalf("EachChunkParallel mismatch: X=%v Y=%v", p.X, p.Y)
		}
	})
}

func TestScheduleParallelStagesAndConflicts(t *testing.T) {
	w := NewWorld()
	pool := NewPool(4)
	defer pool.Close()
	w.SetPool(pool)

	for i := range 10_000 {
		e := w.NewEntity()
		w.Set(e, pos{X: float64(i)})
		w.Set(e, vel{X: 1})
		w.Set(e, acc{X: 2})
		w.Set(e, hp{X: 10})
	}

	qPosVel := w.Query2[pos, vel]()
	qHP := w.Query[hp]()
	qPos := w.Query[pos]()
	qAcc := w.Query[acc]()

	var orderMu sync.Mutex
	var log []string
	record := func(s string) {
		orderMu.Lock()
		log = append(log, s)
		orderMu.Unlock()
	}

	sched := NewSchedule(w)
	// Stage 0: "move" (writes pos, reads vel) and "regen" (writes hp) are independent -> parallel!
	// Inside "move", we also call EachParallel to verify nested parallelism never deadlocks.
	sched.Add("move", func() {
		qPosVel.EachParallel(0, func(_ int, _ Entity, p *pos, v *vel) {
			p.X += v.X
		})
	}, Writes[pos](w), Reads[vel](w))
	sched.Add("regen", func() {
		qHP.Each(func(_ Entity, h *hp) {
			h.X += 1
		})
	}, Writes[hp](w))

	// Stage 1: two concurrent readers of pos -> both run in parallel after "move"!
	sched.Add("readPos1", func() {
		qPos.Each(func(_ Entity, p *pos) { _ = p.X })
		record("readPos1")
	}, Reads[pos](w))
	sched.Add("readPos2", func() {
		qPos.Each(func(_ Entity, p *pos) { _ = p.X })
		record("readPos2")
	}, Reads[pos](w))

	// Stage 2: exclusive barrier -> runs alone after Stage 1.
	sched.Add("cleanup", func() {
		record("cleanup")
	}, Exclusive())

	// Stage 3: runs after exclusive barrier even though acc wasn't touched earlier.
	sched.Add("postAcc", func() {
		qAcc.Each(func(_ Entity, a *acc) { a.X += 1 })
		record("postAcc")
	}, Writes[acc](w))

	stages := sched.Stages()
	if len(stages) != 4 {
		t.Fatalf("Stages() = %v, want 4 stages", stages)
	}
	if len(stages[0]) != 2 || len(stages[1]) != 2 || len(stages[2]) != 1 || len(stages[3]) != 1 {
		t.Fatalf("unexpected stage grouping: %v", stages)
	}

	sched.Run()

	// Verify "cleanup" ran after both readers and before "postAcc".
	if len(log) != 4 || log[2] != "cleanup" || log[3] != "postAcc" {
		t.Fatalf("stage barrier violated: log = %v", log)
	}

	// Verify steady-state Schedule.Run allocates nothing.
	schedNoLog := NewSchedule(w)
	schedNoLog.Add("a", func() { qHP.Each(func(_ Entity, h *hp) { h.X += 1 }) }, Writes[hp](w))
	schedNoLog.Add("b", func() { qAcc.Each(func(_ Entity, a *acc) { a.X += 1 }) }, Writes[acc](w))
	schedNoLog.Build()
	schedNoLog.Run()

	allocs := testing.AllocsPerRun(50, func() {
		schedNoLog.Run()
	})
	if allocs != 0 {
		t.Fatalf("Schedule.Run allocates %.1f times, want 0", allocs)
	}
}

func TestCommandsParallelAndZeroAllocs(t *testing.T) {
	w := NewWorld()
	pool := NewPool(4)
	defer pool.Close()
	w.SetPool(pool)

	const n = 10_000
	for i := range n {
		e := w.NewEntity()
		w.Set(e, hp{X: float64(i%2 - 1)}) // half have -1 (doomed), half have 0 (survive)
		w.Set(e, pos{X: float64(i)})
	}

	var cmds Commands
	q := w.Query[hp]()
	q.EachChunkParallel(0, func(_ int, ents []Entity, hs []hp) {
		var dead []Entity
		for i := range hs {
			if hs[i].X < 0 {
				dead = append(dead, ents[i])
			} else {
				cmds.Set(ents[i], vel{X: 5})
			}
		}
		cmds.DestroyBatch(dead)
	})

	if cmds.Len() != n {
		t.Fatalf("Commands.Len() = %d, want %d", cmds.Len(), n)
	}
	cmds.Apply(w)

	if q.Count() != n/2 {
		t.Fatalf("survivors = %d, want %d", q.Count(), n/2)
	}
	if w.Storage[vel]().Len() != n/2 {
		t.Fatalf("vel count = %d, want %d", w.Storage[vel]().Len(), n/2)
	}

	// Steady-state Commands reuse should allocate nothing.
	e := w.NewEntity()
	w.Set(e, pos{})
	cmds.Set(e, pos{X: 1})
	cmds.Remove[vel](e)
	cmds.Apply(w)

	allocs := testing.AllocsPerRun(50, func() {
		cmds.Set(e, pos{X: 2})
		cmds.Remove[vel](e)
		cmds.Apply(w)
	})
	if allocs != 0 {
		t.Fatalf("steady-state Commands allocates %.1f times, want 0", allocs)
	}
}

func TestManyComponentTypesOver64(t *testing.T) {
	w := NewWorld()

	// Register 66 distinct component types using unique parameterized types
	// so we exercise both IDs < 64 (bitmask) and IDs >= 64 (overflow path).
	type c0 struct{ V int }
	type c1 struct{ V int }
	type c2 struct{ V int }
	type c3 struct{ V int }

	// Fill first 64 slots using distinct array lengths.
	w.Storage[[1]byte]()
	w.Storage[[2]byte]()
	w.Storage[[3]byte]()
	w.Storage[[4]byte]()
	w.Storage[[5]byte]()
	w.Storage[[6]byte]()
	w.Storage[[7]byte]()
	w.Storage[[8]byte]()
	w.Storage[[9]byte]()
	w.Storage[[10]byte]()
	w.Storage[[11]byte]()
	w.Storage[[12]byte]()
	w.Storage[[13]byte]()
	w.Storage[[14]byte]()
	w.Storage[[15]byte]()
	w.Storage[[16]byte]()
	w.Storage[[17]byte]()
	w.Storage[[18]byte]()
	w.Storage[[19]byte]()
	w.Storage[[20]byte]()
	w.Storage[[21]byte]()
	w.Storage[[22]byte]()
	w.Storage[[23]byte]()
	w.Storage[[24]byte]()
	w.Storage[[25]byte]()
	w.Storage[[26]byte]()
	w.Storage[[27]byte]()
	w.Storage[[28]byte]()
	w.Storage[[29]byte]()
	w.Storage[[30]byte]()
	w.Storage[[31]byte]()
	w.Storage[[32]byte]()
	w.Storage[[33]byte]()
	w.Storage[[34]byte]()
	w.Storage[[35]byte]()
	w.Storage[[36]byte]()
	w.Storage[[37]byte]()
	w.Storage[[38]byte]()
	w.Storage[[39]byte]()
	w.Storage[[40]byte]()
	w.Storage[[41]byte]()
	w.Storage[[42]byte]()
	w.Storage[[43]byte]()
	w.Storage[[44]byte]()
	w.Storage[[45]byte]()
	w.Storage[[46]byte]()
	w.Storage[[47]byte]()
	w.Storage[[48]byte]()
	w.Storage[[49]byte]()
	w.Storage[[50]byte]()
	w.Storage[[51]byte]()
	w.Storage[[52]byte]()
	w.Storage[[53]byte]()
	w.Storage[[54]byte]()
	w.Storage[[55]byte]()
	w.Storage[[56]byte]()
	w.Storage[[57]byte]()
	w.Storage[[58]byte]()
	w.Storage[[59]byte]()
	w.Storage[[60]byte]()
	w.Storage[[61]byte]()
	w.Storage[[62]byte]()
	w.Storage[[63]byte]()
	w.Storage[[64]byte]()

	// These 4 live at IDs 64..67 (overflow past uint64 bitmask).
	g := w.Group2[c0, c1]()
	e := w.NewEntity()
	w.Set(e, c0{V: 10})
	w.Set(e, c1{V: 20})
	w.Set(e, c2{V: 30})
	w.Set(e, c3{V: 40})

	if g.Len() != 1 {
		t.Fatalf("overflow Group2.Len() = %d, want 1", g.Len())
	}

	matched := 0
	w.Query4[c0, c1, c2, c3]().Each(func(_ Entity, a *c0, b *c1, c *c2, d *c3) {
		matched++
		if a.V != 10 || b.V != 20 || c.V != 30 || d.V != 40 {
			t.Fatalf("overflow Query4 wrong values")
		}
	})
	if matched != 1 {
		t.Fatalf("overflow Query4 matched %d, want 1", matched)
	}

	w.Destroy(e)
	if g.Len() != 0 || w.Storage[c0]().Len() != 0 || w.Storage[c3]().Len() != 0 {
		t.Fatal("Destroy failed to clean up overflow components (ID >= 64)")
	}
}
