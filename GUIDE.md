# ECS Best Practices Guide

Short, code-first patterns for CPU cache locality, hardware prefetching, and multicore throughput with `ella.to/ecs`.

---

## 1. Keep Hot Components Small and Pointer-Free

Split components by access pattern (Struct-of-Arrays) and avoid pointers/slices/strings in hot loops. Pointer-free structs skip GC scanning and skip zero-on-remove/clean.

```go
// Bad: movement drags sprite, name, and AI state through L1 cache.
type Actor struct {
	X, Y, VX, VY float64
	Name         string   // pointer: forces GC scan + zeroing on Remove/Clean
	SpriteID     int
	Inventory    []uint32 // pointer
}

// Good: small, flat, value-only hot components; cold data lives separately.
type Position struct{ X, Y float64 }
type Velocity struct{ X, Y float64 }
type Sprite   struct{ ID uint32; W, H float32 }
type Meta     struct{ Name string; Inventory []uint32 } // rarely queried
```

---

## 2. Cache Handles at Startup & `Reserve` Upfront

Resolve `Storage`, `Query`, `Group`, and `Events` once in constructors—never inside the frame loop. Pre-size with `Reserve` to avoid slice reallocations during spawn bursts.

```go
type Spawner struct {
	w   *ecs.World
	pos *ecs.Storage[Position]
	vel *ecs.Storage[Velocity]
}

func NewSpawner(w *ecs.World, capacity int) *Spawner {
	w.Reserve(capacity)
	pos := w.Storage[Position]()
	vel := w.Storage[Velocity]()
	pos.Reserve(capacity)
	vel.Reserve(capacity)
	return &Spawner{w: w, pos: pos, vel: vel}
}

func (s *Spawner) Spawn(n int) {
	for range n {
		e := s.w.NewEntity()
		s.pos.Set(e, Position{})
		s.vel.Set(e, Velocity{X: 1, Y: 0.5})
	}
}
```

---

## 3. Use Owning `Group` + `Slices()` for Hot Multi-Component Loops

Under heavy spawn/destroy churn, general sparse-set queries jump randomly across memory. An owning `Group2`/`Group3`/`Group4` keeps matching components permanently packed in lock-step (`pos[i]` and `vel[i]` are always the same entity), giving the CPU prefetcher linear streams with zero sparse lookups.

```go
type PhysicsSystem struct {
	bodies ecs.Group2[Position, Velocity]
}

func NewPhysicsSystem(w *ecs.World) *PhysicsSystem {
	return &PhysicsSystem{bodies: w.Group2[Position, Velocity]()}
}

func (s *PhysicsSystem) Update(dt float64) {
	// Zero sparse lookups, zero per-entity callback overhead.
	_, pos, vel := s.bodies.Slices()
	for i := range pos {
		pos[i].X += vel[i].X * dt
		pos[i].Y += vel[i].Y * dt
	}
}
```

Use `EachChunk` when you want L1/L2 cache-tiled slices (default 1024 elements):

```go
s.bodies.EachChunk(0, func(_ []ecs.Entity, pos []Position, vel []Velocity) {
	for i := range pos {
		pos[i].X += vel[i].X * dt
		pos[i].Y += vel[i].Y * dt
	}
})
```

> **Rule:** A component type can belong to at most one owning `Group` (e.g. `Group2[Position, Velocity]`). Other systems querying `Position` + `Sprite` still use `Query2[Position, Sprite]`.

---

## 4. Call `Storage.Sort()` for Overlapping Queries After Churn

When a component is shared across multiple `Query` passes and cannot be in two groups, sort those storages periodically (e.g. every few seconds or after a wave of deaths). Sorting is O(N) with zero allocations and makes sparse probes strictly monotonic forward for the CPU prefetcher.

```go
// Restores ascending entity-index order in-place (0 allocs).
w.Storage[Position]().Sort()
w.Storage[Sprite]().Sort()
```

---

## 5. Multicore Data Parallelism: `Pool` + `EachChunkParallel`

Attach a reusable `Pool` once at startup so parallel passes reuse workers instead of spawning goroutines every frame. `EachChunkParallel` splits work on 128-element boundaries (no cache-line false sharing) and gives each worker a contiguous slice plus its starting `offset`.

```go
pool := ecs.NewPool(0) // 0 = runtime.GOMAXPROCS(0)
defer pool.Close()

w := ecs.NewWorld()
w.SetPool(pool)

bodies := w.Group3[Position, Velocity, Sprite]()

// Parallel physics update:
bodies.EachChunkParallel(0, func(_ int, _ []ecs.Entity, pos []Position, vel []Velocity, _ []Sprite) {
	for i := range pos {
		pos[i].X += vel[i].X * dt
		pos[i].Y += vel[i].Y * dt
	}
})

// Parallel lock-free output buffer build using chunk offset:
verts := make([]Vertex, bodies.Len()*4)
bodies.EachChunkParallel(0, func(offset int, _ []ecs.Entity, pos []Position, _ []Velocity, sp []Sprite) {
	out := verts[offset*4:]
	for i := range pos {
		writeQuad(out[i*4:i*4+4], pos[i], sp[i])
	}
})
```

For single-component passes, `Query[T]` provides the same `EachChunk` and `EachChunkParallel` methods.

---

## 6. Multicore Task Parallelism: `Schedule`

Run independent systems concurrently across cores by declaring which components each system reads or writes. `Schedule` compiles conflict-free stages once and executes with zero allocations per frame.

```go
sched := ecs.NewSchedule(w)

// Stage 0: physics, animation, and regen touch disjoint components -> run in parallel.
sched.Add("physics", physics.Update, ecs.Writes[Position](w), ecs.Writes[Velocity](w))
sched.Add("anim", anim.Update, ecs.Writes[Animation](w), ecs.Writes[Sprite](w))
sched.Add("regen", regen.Update, ecs.Writes[Health](w))

// Stage 1: both readers run concurrently after Stage 0 finishes.
sched.Add("cull", cull.Update, ecs.Reads[Position](w), ecs.Reads[Sprite](w))
sched.Add("audio", audio.Update, ecs.Reads[Position](w))

// Stage 2: structural mutations (spawn/destroy/flush) run exclusively.
sched.Add("cleanup", cleanup.Update, ecs.Exclusive())

sched.Build() // optional; Run builds lazily on first call

// Every frame:
sched.Run()
```

---

## 7. Structural Changes from Parallel Passes: `Commands`

Never call `w.Destroy`, `w.NewEntity`, `w.Set` (new component), or `w.Remove` inside parallel passes. Collect dead entities into a worker-local slice and flush once per chunk via `DestroyBatch`, then apply on the main goroutine.

```go
var cmds ecs.Commands
healths := w.Query[Health]()

healths.EachChunkParallel(0, func(_ int, ents []ecs.Entity, hp []Health) {
	var dead []ecs.Entity
	for i := range hp {
		if hp[i].Value <= 0 {
			dead = append(dead, ents[i])
		}
	}
	cmds.DestroyBatch(dead) // 1 lock per worker chunk, not per entity
})

// Sync point (main goroutine, 0 allocs in steady state):
cmds.Apply(w)
```

For serial `Each` passes, destroying the **current** entity directly is safe (iteration walks backwards):

```go
healths.Each(func(e ecs.Entity, hp *Health) {
	if hp.Value <= 0 {
		w.Destroy(e)
	}
})
```

---

## 8. Use Tag Components to Carve Subsets

Zero-size structs (`struct{}`) allocate no dense data. Multi-component queries drive from the smallest storage, so pairing a rare tag with large components scales with the tagged subset, not the world size.

```go
type Frozen struct{}
type Burning struct{}

// Only visits burning entities, even if 100k entities have Health.
burning := w.Query2[Burning, Health]()
burning.Each(func(_ ecs.Entity, _ *Burning, hp *Health) {
	hp.Value -= 5 * dt
})
```

---

## 9. Decouple Systems with `Events` & Reload Scenes with `Clean`

- Cache `w.Events[T]()` in producers and `w.Events[T]().Reader()` in consumers.
- Call `w.FlushEvents()` exactly once per frame after all systems run.
- Use `w.Clean()` on scene transitions to drop all entities/components/events while keeping slice capacity and cached queries/groups/storages valid (0 allocations on reload).

```go
type EnemyDied struct{ Entity ecs.Entity; Points int }

// Setup:
died := w.Events[EnemyDied]()
scoreReader := died.Reader()

// Frame loop:
died.Send(EnemyDied{Entity: e, Points: 100})
scoreReader.Each(func(ev EnemyDied) { score += ev.Points })
w.FlushEvents()

// Scene transition (reuses all backing arrays):
w.Clean()
loadNextLevel(w)
```

---

## 10. Determinism: `Snapshot`, `Restore`, `Checksum`

*Since v0.0.7.* The same setup plus the same sequence of operations always produces the same world: same entity IDs, same iteration order, same bytes. That holds for parallel passes too, since `Commands.Apply` orders commands by entity rather than by which worker got there first. Rollback netcode, lockstep and replays build on three calls:

```go
var ring [64]ecs.Snapshot // reused every lap: no allocations once warm

w.Snapshot(&ring[tick%64])   // save
w.Restore(&ring[old%64])     // rewind; cached queries, groups and storages stay valid
sum := w.Checksum()          // equal on two machines <=> they have not diverged

state := w.AppendState(nil)  // full state for a late joiner...
err := other.LoadState(state) // ...validated before it is applied
```

What systems have to do to keep it that way:

- Create every `Query`, `Group`, `Events` and reader at setup, in the same order on every machine, before the first entity exists.
- Take time and input as arguments. No `time.Now`, no global `math/rand`. A `rand.PCG` from `math/rand/v2` is a plain value: store it in a component and it is saved and restored with everything else.
- Never let map iteration order decide anything. Components holding maps cannot be checksummed.
- Read events with `TrackedReader` in systems that get re-run after a `Restore`. Use a plain `Reader` for sound and effects, so a replay does not play them twice.
- Put render-only data on entities with `w.MarkLocal[Sprite]()`. It is skipped by checksums and not rewound, and dropped if the restore un-creates its entity.
- In `EachParallel`, write only to the current entity or a slot of your own. Float sums accumulated per worker depend on the worker count.
- Floats are reproducible on one architecture, but Go may fuse `x*y + z` into one rounding on arm64 and not on amd64. Write `float64(x*y) + z` to forbid that, and avoid `math.Sin` and friends, or use integers, when different CPUs must agree exactly.

---

## Quick Decision Cheat Sheet

| Situation | Use |
|---|---|
| Hot loop over 1 component | `Query[A].EachChunk` or `EachChunkParallel` |
| Hot loop over 2–4 components (especially with churn) | `Group2`–`Group4` + `Slices()` or `EachChunkParallel` |
| Overlapping queries sharing a component | `Query2`–`Query5` + periodic `Storage.Sort()` |
| Multiple independent systems per frame | `Schedule` (`Reads` / `Writes` / `Exclusive`) |
| Parallel passes every frame | `w.SetPool(ecs.NewPool(0))` (with `defer pool.Close()`) |
| Destroying / modifying structure in parallel | `Commands` (`DestroyBatch` + `Apply`) |
| Burst spawning without stalls | `w.Reserve(n)` + cached `Storage[T].Reserve(n)` |
| Scene reset without GC churn | `w.Clean()` |
| Rewind, replay, or compare worlds across machines | `w.Snapshot` / `w.Restore` / `w.Checksum` |
| Send a whole world to another machine | `w.AppendState` / `w.LoadState` |
