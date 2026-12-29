package ecs

// Query iterates every entity that has component A.
//
// Create a query once (typically when a system is constructed) and reuse it
// every frame: construction resolves the storage, so Each is just a loop over
// a packed slice.
type Query[A any] struct {
	w *World
	a *Storage[A]
}

// Query returns a query over all entities with component A.
func (w *World) Query[A any]() Query[A] {
	return Query[A]{w: w, a: w.Storage[A]()}
}

// Count returns the number of matching entities.
func (q Query[A]) Count() int { return q.a.Len() }

// Each calls fn for every entity with component A. Iteration runs backwards
// over the dense slice, so destroying the current entity (or removing its A
// component) inside fn is safe.
func (q Query[A]) Each(fn func(Entity, *A)) {
	dense := q.a.dense
	if len(dense) == 0 {
		return
	}
	entities := q.a.entities[:len(dense)]
	for d := len(dense) - 1; d >= 0; d-- {
		fn(entities[d], &dense[d])
	}
}

// EachChunk calls fn with contiguous slices of up to chunkSize elements
// (default 1024 if chunkSize <= 0). Iteration is forward with zero per-entity
// callback overhead. No structural changes to the world are allowed during the
// pass.
func (q Query[A]) EachChunk(chunkSize int, fn func([]Entity, []A)) {
	dense := q.a.dense
	if chunkSize <= 0 {
		chunkSize = defaultChunkSize
	}
	entities := q.a.entities[:len(dense)]
	for lo := 0; lo < len(dense); lo += chunkSize {
		hi := min(lo+chunkSize, len(dense))
		fn(entities[lo:hi:hi], dense[lo:hi:hi])
	}
}

// EachParallel calls fn for every entity with component A, splitting the
// pass across worker goroutines. fn receives the entity's dense slot index —
// stable for the duration of the pass and unique per entity, so concurrent
// workers can write results into disjoint slots of one shared buffer with no
// locks (e.g. vertices at index*4).
//
// workers selects the parallelism: <= 0 means one worker per CPU
// (runtime.GOMAXPROCS(0)), and 1 runs inline on the calling goroutine with no
// goroutines or synchronization at all. Chunk boundaries are aligned to
// 128 elements to prevent cache-line false sharing between cores, and small
// passes always run inline, so EachParallel(0, fn) is safe as a default.
//
// Unlike Each, iteration is forward and NO structural change to the world
// (Destroy, Remove, Set of a new component, NewEntity) is allowed anywhere
// during the pass. No two workers ever see the same entity.
func (q Query[A]) EachParallel(workers int, fn func(int, Entity, *A)) {
	dense := q.a.dense
	n := len(dense)
	if n == 0 {
		return
	}
	entities := q.a.entities[:n]
	dispatchRange(q.w.pool, n, workers, func(lo, hi int) {
		for d := lo; d < hi; d++ {
			fn(d, entities[d], &dense[d])
		}
	})
}

// EachChunkParallel splits component A's dense slice into cache-line-aligned
// contiguous slices and calls fn(offset, entities, a) concurrently across
// workers. Element k of a chunk corresponds to dense slot offset+k.
func (q Query[A]) EachChunkParallel(workers int, fn func(int, []Entity, []A)) {
	dense := q.a.dense
	n := len(dense)
	if n == 0 {
		return
	}
	entities := q.a.entities[:n]
	dispatchRange(q.w.pool, n, workers, func(lo, hi int) {
		fn(lo, entities[lo:hi:hi], dense[lo:hi:hi])
	})
}

// alignedLen2 returns the exact count of lock-step aligned entities if A and B
// are guaranteed to share identical entity ordering over [0 : n), or -1 if
// sparse probing is required.
func alignedLen2[A, B any](a *Storage[A], b *Storage[B]) int {
	if a.identity && b.identity {
		return min(len(a.dense), len(b.dense))
	}
	if g := a.group; g != nil && g == b.group && g.arity == 2 {
		return int(g.size)
	}
	return -1
}

// Query2 iterates every entity that has both components A and B.
type Query2[A, B any] struct {
	w *World
	a *Storage[A]
	b *Storage[B]
}

// Query2 returns a query over all entities with components A and B.
func (w *World) Query2[A, B any]() Query2[A, B] {
	return Query2[A, B]{w: w, a: w.Storage[A](), b: w.Storage[B]()}
}

// Each calls fn for every entity with both A and B. When A and B are lock-step
// aligned (via identity order or an owning Group2), iteration scans contiguous
// slices directly with zero sparse lookups; otherwise it walks the smaller
// storage and probes the other. As with Query.Each, destroying the current
// entity inside fn is safe.
func (q Query2[A, B]) Each(fn func(Entity, *A, *B)) {
	if n := alignedLen2(q.a, q.b); n >= 0 {
		if n == 0 {
			return
		}
		ae, ad, bd := q.a.entities[:n], q.a.dense[:n], q.b.dense[:n]
		for d := n - 1; d >= 0; d-- {
			fn(ae[d], &ad[d], &bd[d])
		}
		return
	}
	q.eachSparse(fn)
}

// eachSparse walks the smaller storage and probes the other. While the probed
// storage is in identity order it is indexed directly; fn may break that order by
// destroying the entity it is visiting, so the flag is re-checked after every
// call and the rest of the pass falls back to sparse lookups.
func (q Query2[A, B]) eachSparse(fn func(Entity, *A, *B)) {
	a, b := q.a, q.b
	// Prefer the smaller storage as driver; on tie, prefer non-identity so the
	// probed storage can skip its sparse array if it is in identity order.
	if a.Len() < b.Len() || (a.Len() == b.Len() && (!a.identity || b.identity)) {
		ad := a.dense
		if len(ad) == 0 {
			return
		}
		ae := a.entities[:len(ad)]
		bd := b.dense
		if b.identity {
			lim := uint32(len(bd))
			for d := len(ad) - 1; d >= 0; d-- {
				e := ae[d]
				if idx := e.index(); idx < lim {
					fn(e, &ad[d], &bd[idx])
					if !b.identity {
						q.probeFromA(d, fn)
						return
					}
				}
			}
			return
		}
		q.probeFromA(len(ad), fn)
	} else {
		bd := b.dense
		if len(bd) == 0 {
			return
		}
		be := b.entities[:len(bd)]
		ad := a.dense
		if a.identity {
			lim := uint32(len(ad))
			for d := len(bd) - 1; d >= 0; d-- {
				e := be[d]
				if idx := e.index(); idx < lim {
					fn(e, &ad[idx], &bd[d])
					if !a.identity {
						q.probeFromB(d, fn)
						return
					}
				}
			}
			return
		}
		q.probeFromB(len(bd), fn)
	}
}

// probeFromA visits slots [0, n) of A through the other storage's sparse array.
func (q Query2[A, B]) probeFromA(n int, fn func(Entity, *A, *B)) {
	ad, ae := q.a.dense[:n], q.a.entities[:n]
	bd, bs := q.b.dense, q.b.sparse
	bsLen := uint32(len(bs))
	for i := len(ad) - 1; i >= 0; i-- {
		e := ae[i]
		if idx := e.index(); idx < bsLen {
			if bi := bs[idx]; bi != none {
				fn(e, &ad[i], &bd[bi])
			}
		}
	}
}

// probeFromB visits slots [0, n) of B through the other storage's sparse array.
func (q Query2[A, B]) probeFromB(n int, fn func(Entity, *A, *B)) {
	bd, be := q.b.dense[:n], q.b.entities[:n]
	ad, as := q.a.dense, q.a.sparse
	asLen := uint32(len(as))
	for i := len(bd) - 1; i >= 0; i-- {
		e := be[i]
		if idx := e.index(); idx < asLen {
			if ai := as[idx]; ai != none {
				fn(e, &ad[ai], &bd[i])
			}
		}
	}
}

// Len returns the number of dense slots in the driving storage (component A):
// an upper bound on matches, and the slot-index space of EachParallel.
func (q Query2[A, B]) Len() int { return q.a.Len() }

// EachParallel is the multi-goroutine variant of Each — see Query.EachParallel
// for the workers semantics and rules. Unlike Each it always drives from A's
// storage (so slot indices lie in [0, Len())) and skips entities lacking B.
func (q Query2[A, B]) EachParallel(workers int, fn func(int, Entity, *A, *B)) {
	if n := alignedLen2(q.a, q.b); n >= 0 {
		if n == 0 {
			return
		}
		ae, ad, bd := q.a.entities[:n], q.a.dense[:n], q.b.dense[:n]
		dispatchRange(q.w.pool, n, workers, func(lo, hi int) {
			for d := lo; d < hi; d++ {
				fn(d, ae[d], &ad[d], &bd[d])
			}
		})
		return
	}
	n := q.a.Len()
	if n == 0 {
		return
	}
	ae, ad := q.a.entities[:n], q.a.dense[:n]
	bd, bs := q.b.dense, q.b.sparse
	bsLen := uint32(len(bs))
	dispatchRange(q.w.pool, n, workers, func(lo, hi int) {
		for d := lo; d < hi; d++ {
			e := ae[d]
			idx := e.index()
			if idx < bsLen {
				if bi := bs[idx]; bi != none {
					fn(d, e, &ad[d], &bd[bi])
				}
			}
		}
	})
}

func alignedLen3[A, B, C any](a *Storage[A], b *Storage[B], c *Storage[C]) int {
	if a.identity && b.identity && c.identity {
		return min(len(a.dense), len(b.dense), len(c.dense))
	}
	if g := a.group; g != nil && g == b.group && g == c.group && g.arity == 3 {
		return int(g.size)
	}
	return -1
}

// Query3 iterates every entity that has components A, B, and C.
type Query3[A, B, C any] struct {
	w *World
	a *Storage[A]
	b *Storage[B]
	c *Storage[C]
}

// Query3 returns a query over all entities with components A, B, and C.
func (w *World) Query3[A, B, C any]() Query3[A, B, C] {
	return Query3[A, B, C]{w: w, a: w.Storage[A](), b: w.Storage[B](), c: w.Storage[C]()}
}

// Each calls fn for every entity with all of A, B, and C. When all three
// storages are lock-step aligned, iteration streams contiguous slices with zero
// sparse lookups; otherwise it walks the smallest storage and probes the other
// two. As with Query.Each, destroying the current entity inside fn is safe.
func (q Query3[A, B, C]) Each(fn func(Entity, *A, *B, *C)) {
	if n := alignedLen3(q.a, q.b, q.c); n >= 0 {
		if n == 0 {
			return
		}
		ae, ad, bd, cd := q.a.entities[:n], q.a.dense[:n], q.b.dense[:n], q.c.dense[:n]
		for d := n - 1; d >= 0; d-- {
			fn(ae[d], &ad[d], &bd[d], &cd[d])
		}
		return
	}
	q.eachSparse(fn)
}

func (q Query3[A, B, C]) eachSparse(fn func(Entity, *A, *B, *C)) {
	a, b, c := q.a, q.b, q.c
	la, lb, lc := a.Len(), b.Len(), c.Len()
	if la == 0 || lb == 0 || lc == 0 {
		return
	}
	// Pick the smallest storage as driver. When lengths tie, prefer a
	// non-identity storage so the other storages can use direct indexing if
	// they are in identity order.
	driver := 0
	minLen := la
	driverIdent := a.identity
	if lb < minLen || (lb == minLen && driverIdent && !b.identity) {
		driver, minLen, driverIdent = 1, lb, b.identity
	}
	if lc < minLen || (lc == minLen && driverIdent && !c.identity) {
		driver = 2
	}

	ad, bd, cd := a.dense, b.dense, c.dense
	switch driver {
	case 0:
		ae := a.entities[:la]
		if b.identity && c.identity {
			lim := uint32(min(lb, lc))
			bd, cd := bd[:lim], cd[:lim]
			for d := la - 1; d >= 0; d-- {
				e := ae[d]
				if idx := e.index(); idx < lim {
					fn(e, &ad[d], &bd[idx], &cd[idx])
					if !b.identity || !c.identity {
						q.probeFromA(d, fn)
						return
					}
				}
			}
			return
		}
		q.probeFromA(la, fn)
	case 1:
		be := b.entities[:lb]
		if a.identity && c.identity {
			lim := uint32(min(la, lc))
			ad, cd := ad[:lim], cd[:lim]
			for d := lb - 1; d >= 0; d-- {
				e := be[d]
				if idx := e.index(); idx < lim {
					fn(e, &ad[idx], &bd[d], &cd[idx])
					if !a.identity || !c.identity {
						q.probeFromB(d, fn)
						return
					}
				}
			}
			return
		}
		q.probeFromB(lb, fn)
	default:
		ce := c.entities[:lc]
		if a.identity && b.identity {
			lim := uint32(min(la, lb))
			ad, bd := ad[:lim], bd[:lim]
			for d := lc - 1; d >= 0; d-- {
				e := ce[d]
				if idx := e.index(); idx < lim {
					fn(e, &ad[idx], &bd[idx], &cd[d])
					if !a.identity || !b.identity {
						q.probeFromC(d, fn)
						return
					}
				}
			}
			return
		}
		q.probeFromC(lc, fn)
	}
}

// probeFromA visits slots [0, n) of A through the other storages' sparse arrays.
func (q Query3[A, B, C]) probeFromA(n int, fn func(Entity, *A, *B, *C)) {
	ad, ae := q.a.dense[:n], q.a.entities[:n]
	bd, bs := q.b.dense, q.b.sparse
	cd, cs := q.c.dense, q.c.sparse
	bsLen, csLen := uint32(len(bs)), uint32(len(cs))
	for i := len(ad) - 1; i >= 0; i-- {
		e := ae[i]
		idx := e.index()
		if idx >= bsLen || idx >= csLen {
			continue
		}
		bi := bs[idx]
		if bi == none {
			continue
		}
		ci := cs[idx]
		if ci == none {
			continue
		}
		fn(e, &ad[i], &bd[bi], &cd[ci])
	}
}

// probeFromB visits slots [0, n) of B through the other storages' sparse arrays.
func (q Query3[A, B, C]) probeFromB(n int, fn func(Entity, *A, *B, *C)) {
	bd, be := q.b.dense[:n], q.b.entities[:n]
	ad, as := q.a.dense, q.a.sparse
	cd, cs := q.c.dense, q.c.sparse
	asLen, csLen := uint32(len(as)), uint32(len(cs))
	for i := len(bd) - 1; i >= 0; i-- {
		e := be[i]
		idx := e.index()
		if idx >= asLen || idx >= csLen {
			continue
		}
		ai := as[idx]
		if ai == none {
			continue
		}
		ci := cs[idx]
		if ci == none {
			continue
		}
		fn(e, &ad[ai], &bd[i], &cd[ci])
	}
}

// probeFromC visits slots [0, n) of C through the other storages' sparse arrays.
func (q Query3[A, B, C]) probeFromC(n int, fn func(Entity, *A, *B, *C)) {
	cd, ce := q.c.dense[:n], q.c.entities[:n]
	ad, as := q.a.dense, q.a.sparse
	bd, bs := q.b.dense, q.b.sparse
	asLen, bsLen := uint32(len(as)), uint32(len(bs))
	for i := len(cd) - 1; i >= 0; i-- {
		e := ce[i]
		idx := e.index()
		if idx >= asLen || idx >= bsLen {
			continue
		}
		ai := as[idx]
		if ai == none {
			continue
		}
		bi := bs[idx]
		if bi == none {
			continue
		}
		fn(e, &ad[ai], &bd[bi], &cd[i])
	}
}

// Len returns the number of dense slots in the driving storage (component A):
// an upper bound on matches, and the slot-index space of EachParallel.
func (q Query3[A, B, C]) Len() int { return q.a.Len() }

// EachParallel is the multi-goroutine variant of Each — see Query.EachParallel
// for the workers semantics and rules. Unlike Each it always drives from A's
// storage and skips entities lacking B or C.
func (q Query3[A, B, C]) EachParallel(workers int, fn func(int, Entity, *A, *B, *C)) {
	if n := alignedLen3(q.a, q.b, q.c); n >= 0 {
		if n == 0 {
			return
		}
		ae, ad, bd, cd := q.a.entities[:n], q.a.dense[:n], q.b.dense[:n], q.c.dense[:n]
		dispatchRange(q.w.pool, n, workers, func(lo, hi int) {
			for d := lo; d < hi; d++ {
				fn(d, ae[d], &ad[d], &bd[d], &cd[d])
			}
		})
		return
	}
	n := q.a.Len()
	if n == 0 {
		return
	}
	ae, ad := q.a.entities[:n], q.a.dense[:n]
	bd, bs := q.b.dense, q.b.sparse
	cd, cs := q.c.dense, q.c.sparse
	bsLen, csLen := uint32(len(bs)), uint32(len(cs))
	dispatchRange(q.w.pool, n, workers, func(lo, hi int) {
		for d := lo; d < hi; d++ {
			e := ae[d]
			idx := e.index()
			if idx >= bsLen || idx >= csLen {
				continue
			}
			bi := bs[idx]
			if bi == none {
				continue
			}
			ci := cs[idx]
			if ci == none {
				continue
			}
			fn(d, e, &ad[d], &bd[bi], &cd[ci])
		}
	})
}

func alignedLen4[A, B, C, D any](a *Storage[A], b *Storage[B], c *Storage[C], d *Storage[D]) int {
	if a.identity && b.identity && c.identity && d.identity {
		return min(len(a.dense), len(b.dense), len(c.dense), len(d.dense))
	}
	if g := a.group; g != nil && g == b.group && g == c.group && g == d.group && g.arity == 4 {
		return int(g.size)
	}
	return -1
}

// smallest returns the shortest of the given entity lists — the driver side
// for a multi-component query.
func smallest(lists ...[]Entity) []Entity {
	driver := lists[0]
	for _, l := range lists[1:] {
		if len(l) < len(driver) {
			driver = l
		}
	}
	return driver
}

// Query4 iterates every entity that has components A, B, C, and D.
type Query4[A, B, C, D any] struct {
	w *World
	a *Storage[A]
	b *Storage[B]
	c *Storage[C]
	d *Storage[D]
}

// Query4 returns a query over all entities with components A, B, C, and D.
func (w *World) Query4[A, B, C, D any]() Query4[A, B, C, D] {
	return Query4[A, B, C, D]{
		w: w,
		a: w.Storage[A](), b: w.Storage[B](), c: w.Storage[C](), d: w.Storage[D](),
	}
}

// Each calls fn for every entity with all of A, B, C, and D. When all four
// storages are lock-step aligned, iteration streams contiguous slices with zero
// sparse lookups; otherwise it walks the smallest storage and filters with the
// world's component bitmask before probing the others. As with Query.Each,
// destroying the current entity inside fn is safe.
func (q Query4[A, B, C, D]) Each(fn func(Entity, *A, *B, *C, *D)) {
	if n := alignedLen4(q.a, q.b, q.c, q.d); n >= 0 {
		if n == 0 {
			return
		}
		ae, ad, bd, cd, dd := q.a.entities[:n], q.a.dense[:n], q.b.dense[:n], q.c.dense[:n], q.d.dense[:n]
		for i := n - 1; i >= 0; i-- {
			fn(ae[i], &ad[i], &bd[i], &cd[i], &dd[i])
		}
		return
	}
	q.eachSparse(fn)
}

func (q Query4[A, B, C, D]) eachSparse(fn func(Entity, *A, *B, *C, *D)) {
	a, b, c, d := q.a, q.b, q.c, q.d
	driver := smallest(a.entities, b.entities, c.entities, d.entities)
	if len(driver) == 0 {
		return
	}
	ad, bd, cd, dd := a.dense, b.dense, c.dense, d.dense
	as, bs, cs, ds := a.sparse, b.sparse, c.sparse, d.sparse
	if a.bit != 0 && b.bit != 0 && c.bit != 0 && d.bit != 0 {
		req := a.bit | b.bit | c.bit | d.bit
		masks := q.w.masks
		for i := len(driver) - 1; i >= 0; i-- {
			e := driver[i]
			idx := e.index()
			if (masks[idx] & req) != req {
				continue
			}
			fn(e, &ad[as[idx]], &bd[bs[idx]], &cd[cs[idx]], &dd[ds[idx]])
		}
		return
	}
	for i := len(driver) - 1; i >= 0; i-- {
		e := driver[i]
		idx := e.index()
		ai := a.denseIndex(idx)
		if ai == none {
			continue
		}
		bi := b.denseIndex(idx)
		if bi == none {
			continue
		}
		ci := c.denseIndex(idx)
		if ci == none {
			continue
		}
		di := d.denseIndex(idx)
		if di == none {
			continue
		}
		fn(e, &ad[ai], &bd[bi], &cd[ci], &dd[di])
	}
}

// Len returns the number of dense slots in the driving storage (component A):
// an upper bound on matches, and the slot-index space of EachParallel.
func (q Query4[A, B, C, D]) Len() int { return q.a.Len() }

// EachParallel is the multi-goroutine variant of Each — see Query.EachParallel
// for the workers semantics and rules. Unlike Each it always drives from A's
// storage and skips entities lacking any other component.
func (q Query4[A, B, C, D]) EachParallel(workers int, fn func(int, Entity, *A, *B, *C, *D)) {
	if n := alignedLen4(q.a, q.b, q.c, q.d); n >= 0 {
		if n == 0 {
			return
		}
		ae, ad, bd, cd, dd := q.a.entities[:n], q.a.dense[:n], q.b.dense[:n], q.c.dense[:n], q.d.dense[:n]
		dispatchRange(q.w.pool, n, workers, func(lo, hi int) {
			for i := lo; i < hi; i++ {
				fn(i, ae[i], &ad[i], &bd[i], &cd[i], &dd[i])
			}
		})
		return
	}
	n := q.a.Len()
	if n == 0 {
		return
	}
	a, b, c, d := q.a, q.b, q.c, q.d
	ae, ad := a.entities[:n], a.dense[:n]
	bd, cd, dd := b.dense, c.dense, d.dense
	bs, cs, ds := b.sparse, c.sparse, d.sparse
	if a.bit != 0 && b.bit != 0 && c.bit != 0 && d.bit != 0 {
		req := a.bit | b.bit | c.bit | d.bit
		masks := q.w.masks
		dispatchRange(q.w.pool, n, workers, func(lo, hi int) {
			for i := lo; i < hi; i++ {
				e := ae[i]
				idx := e.index()
				if (masks[idx] & req) != req {
					continue
				}
				fn(i, e, &ad[i], &bd[bs[idx]], &cd[cs[idx]], &dd[ds[idx]])
			}
		})
		return
	}
	dispatchRange(q.w.pool, n, workers, func(lo, hi int) {
		for i := lo; i < hi; i++ {
			e := ae[i]
			idx := e.index()
			bi := b.denseIndex(idx)
			if bi == none {
				continue
			}
			ci := c.denseIndex(idx)
			if ci == none {
				continue
			}
			di := d.denseIndex(idx)
			if di == none {
				continue
			}
			fn(i, e, &ad[i], &bd[bi], &cd[ci], &dd[di])
		}
	})
}

func alignedLen5[A, B, C, D, E any](a *Storage[A], b *Storage[B], c *Storage[C], d *Storage[D], e *Storage[E]) int {
	if a.identity && b.identity && c.identity && d.identity && e.identity {
		return min(len(a.dense), len(b.dense), len(c.dense), len(d.dense), len(e.dense))
	}
	return -1
}

// Query5 iterates every entity that has components A, B, C, D, and E.
type Query5[A, B, C, D, E any] struct {
	w *World
	a *Storage[A]
	b *Storage[B]
	c *Storage[C]
	d *Storage[D]
	e *Storage[E]
}

// Query5 returns a query over all entities with components A, B, C, D, and E.
func (w *World) Query5[A, B, C, D, E any]() Query5[A, B, C, D, E] {
	return Query5[A, B, C, D, E]{
		w: w,
		a: w.Storage[A](), b: w.Storage[B](), c: w.Storage[C](), d: w.Storage[D](), e: w.Storage[E](),
	}
}

// Each calls fn for every entity with all of A, B, C, D, and E. It walks the
// smallest of the five storages and probes the others, so cost scales with
// the rarest component. As with Query.Each, destroying the current entity
// inside fn is safe.
func (q Query5[A, B, C, D, E]) Each(fn func(Entity, *A, *B, *C, *D, *E)) {
	if n := alignedLen5(q.a, q.b, q.c, q.d, q.e); n >= 0 {
		if n == 0 {
			return
		}
		ae := q.a.entities[:n]
		ad, bd, cd, dd, ed := q.a.dense[:n], q.b.dense[:n], q.c.dense[:n], q.d.dense[:n], q.e.dense[:n]
		for i := n - 1; i >= 0; i-- {
			fn(ae[i], &ad[i], &bd[i], &cd[i], &dd[i], &ed[i])
		}
		return
	}
	q.eachSparse(fn)
}

func (q Query5[A, B, C, D, E]) eachSparse(fn func(Entity, *A, *B, *C, *D, *E)) {
	a, b, c, d, es := q.a, q.b, q.c, q.d, q.e
	driver := smallest(a.entities, b.entities, c.entities, d.entities, es.entities)
	if len(driver) == 0 {
		return
	}
	ad, bd, cd, dd, ed := a.dense, b.dense, c.dense, d.dense, es.dense
	as, bs, cs, ds, ess := a.sparse, b.sparse, c.sparse, d.sparse, es.sparse
	if a.bit != 0 && b.bit != 0 && c.bit != 0 && d.bit != 0 && es.bit != 0 {
		req := a.bit | b.bit | c.bit | d.bit | es.bit
		masks := q.w.masks
		for i := len(driver) - 1; i >= 0; i-- {
			ent := driver[i]
			idx := ent.index()
			if (masks[idx] & req) != req {
				continue
			}
			fn(ent, &ad[as[idx]], &bd[bs[idx]], &cd[cs[idx]], &dd[ds[idx]], &ed[ess[idx]])
		}
		return
	}
	for i := len(driver) - 1; i >= 0; i-- {
		ent := driver[i]
		idx := ent.index()
		ai := a.denseIndex(idx)
		if ai == none {
			continue
		}
		bi := b.denseIndex(idx)
		if bi == none {
			continue
		}
		ci := c.denseIndex(idx)
		if ci == none {
			continue
		}
		di := d.denseIndex(idx)
		if di == none {
			continue
		}
		ei := es.denseIndex(idx)
		if ei == none {
			continue
		}
		fn(ent, &ad[ai], &bd[bi], &cd[ci], &dd[di], &ed[ei])
	}
}

// Len returns the number of dense slots in the driving storage (component A):
// an upper bound on matches, and the slot-index space of EachParallel.
func (q Query5[A, B, C, D, E]) Len() int { return q.a.Len() }

// EachParallel is the multi-goroutine variant of Each — see Query.EachParallel
// for the workers semantics and rules. Unlike Each it always drives from A's
// storage and skips entities lacking any other component.
func (q Query5[A, B, C, D, E]) EachParallel(workers int, fn func(int, Entity, *A, *B, *C, *D, *E)) {
	if n := alignedLen5(q.a, q.b, q.c, q.d, q.e); n >= 0 {
		if n == 0 {
			return
		}
		ae := q.a.entities[:n]
		ad, bd, cd, dd, ed := q.a.dense[:n], q.b.dense[:n], q.c.dense[:n], q.d.dense[:n], q.e.dense[:n]
		dispatchRange(q.w.pool, n, workers, func(lo, hi int) {
			for i := lo; i < hi; i++ {
				fn(i, ae[i], &ad[i], &bd[i], &cd[i], &dd[i], &ed[i])
			}
		})
		return
	}
	n := q.a.Len()
	if n == 0 {
		return
	}
	a, b, c, d, es := q.a, q.b, q.c, q.d, q.e
	ae, ad := a.entities[:n], a.dense[:n]
	bd, cd, dd, ed := b.dense, c.dense, d.dense, es.dense
	bs, cs, ds, ess := b.sparse, c.sparse, d.sparse, es.sparse
	if a.bit != 0 && b.bit != 0 && c.bit != 0 && d.bit != 0 && es.bit != 0 {
		req := a.bit | b.bit | c.bit | d.bit | es.bit
		masks := q.w.masks
		dispatchRange(q.w.pool, n, workers, func(lo, hi int) {
			for i := lo; i < hi; i++ {
				ent := ae[i]
				idx := ent.index()
				if (masks[idx] & req) != req {
					continue
				}
				fn(i, ent, &ad[i], &bd[bs[idx]], &cd[cs[idx]], &dd[ds[idx]], &ed[ess[idx]])
			}
		})
		return
	}
	dispatchRange(q.w.pool, n, workers, func(lo, hi int) {
		for i := lo; i < hi; i++ {
			ent := ae[i]
			idx := ent.index()
			bi := b.denseIndex(idx)
			if bi == none {
				continue
			}
			ci := c.denseIndex(idx)
			if ci == none {
				continue
			}
			di := d.denseIndex(idx)
			if di == none {
				continue
			}
			ei := es.denseIndex(idx)
			if ei == none {
				continue
			}
			fn(i, ent, &ad[i], &bd[bi], &cd[ci], &dd[di], &ed[ei])
		}
	})
}
