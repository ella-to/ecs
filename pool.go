package ecs

import (
	"runtime"
	"sync"
	"sync/atomic"
)

// cacheLineSize covers both 64-byte (x86-64) and 128-byte (Apple Silicon / ARM64)
// cache lines to prevent false sharing between concurrent workers.
const cacheLineSize = 128

// parallelAlign rounds parallel chunk sizes up to a multiple of 128 elements.
// Even for 1-byte components, 128 elements is a full 128-byte cache line, so
// adjacent workers never touch the same cache line at chunk boundaries.
const parallelAlign = 128

// minParallelChunk is the smallest slice of a pass worth a goroutine: below
// a few thousand entities the fan-out overhead outweighs the parallelism, so
// parallel passes cap their worker count to keep chunks at least this large.
const minParallelChunk = 4096

// spinIters is how many atomic loads a worker polls before parking on its
// channel. Back-to-back frame passes (e.g. physics -> render) wake all cores
// in ~100 ns without kernel futex syscalls, while idle pools park at 0% CPU.
const spinIters = 256

type poolWorker struct {
	wake   chan struct{}
	parked atomic.Bool
	_      [cacheLineSize]byte
}

// Pool is a reusable worker pool for parallel queries and scheduled stages.
// Attach one to a World via World.SetPool to eliminate per-pass goroutine
// creation overhead. Call Close when the pool is no longer needed.
type Pool struct {
	mu      sync.Mutex
	workers []poolWorker
	wg      sync.WaitGroup
	closed  bool
	seq     uint64

	// Active job fields: written by dispatcher before publishing gen, read
	// only by active workers (idx < active) which the dispatcher waits for via
	// rem/done before modifying these fields again.
	rangeFn func(lo, hi int)
	tasks   []func()
	n       int
	chunk   int

	_    [cacheLineSize]byte
	gen  atomic.Uint64 // (seq << 16) | uint64(active); active == 0 means closed
	_    [cacheLineSize]byte
	rem  atomic.Int32
	next atomic.Int32 // next unclaimed index into tasks
	_    [cacheLineSize]byte
	done chan struct{}
}

// NewPool starts a worker pool with the given total concurrency (including the
// calling goroutine). Passing workers <= 0 uses runtime.GOMAXPROCS(0).
func NewPool(workers int) *Pool {
	if workers <= 0 {
		workers = runtime.GOMAXPROCS(0)
	}
	if workers > 0xffff {
		workers = 0xffff
	}
	bg := max(workers-1, 0)
	p := &Pool{
		workers: make([]poolWorker, bg),
		done:    make(chan struct{}, 1),
	}
	for i := range bg {
		w := &p.workers[i]
		w.wake = make(chan struct{}, 1)
		p.wg.Add(1)
		go p.runWorker(i, w)
	}
	return p
}

// Workers returns the total concurrency of the pool (background workers + caller).
func (p *Pool) Workers() int {
	return len(p.workers) + 1
}

// Close shuts down all background worker goroutines and waits for them to exit.
// Calling Close more than once is safe.
func (p *Pool) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	p.seq++
	p.gen.Store(p.seq << 16) // active == 0 signals shutdown
	for i := range p.workers {
		close(p.workers[i].wake)
	}
	p.mu.Unlock()
	p.wg.Wait()
}

func (p *Pool) runWorker(id int, w *poolWorker) {
	defer p.wg.Done()
	idx := id + 1
	var myGen uint64
	for {
		var next uint64
		for range spinIters {
			if g := p.gen.Load(); g != myGen {
				next = g
				break
			}
		}
		for next == 0 {
			w.parked.Store(true)
			if g := p.gen.Load(); g != myGen {
				w.parked.Store(false)
				next = g
				break
			}
			if _, ok := <-w.wake; !ok {
				return
			}
			w.parked.Store(false)
			if g := p.gen.Load(); g != myGen {
				next = g
				break
			}
		}
		myGen = next
		active := int(next & 0xffff)
		if active == 0 {
			return
		}
		if idx >= active {
			continue
		}
		if p.tasks != nil {
			p.runTasks(idx)
		} else {
			lo := idx * p.chunk
			hi := min(lo+p.chunk, p.n)
			p.rangeFn(lo, hi)
		}
		if p.rem.Add(-1) == 0 {
			p.done <- struct{}{}
		}
	}
}

// runTasks runs tasks[i], then keeps claiming unstarted tasks until none are
// left.
func (p *Pool) runTasks(i int) {
	for ; i < len(p.tasks); i = int(p.next.Add(1)) - 1 {
		p.tasks[i]()
	}
}

func (p *Pool) publish(active int) {
	p.seq++
	p.gen.Store((p.seq << 16) | uint64(active))
	woke := false
	for i := range active - 1 {
		if p.workers[i].parked.Load() {
			select {
			case p.workers[i].wake <- struct{}{}:
				woke = true
			default:
			}
		}
	}
	if woke {
		flushRunNext()
	}
}

// flushRunNext makes the goroutine this one readied last immediately stealable.
//
// The scheduler keeps that goroutine in the current P's runnext slot, which
// other Ps only steal after a back-off sleep (tens of microseconds on Linux).
// The caller is about to run its own share of the pass, so without this the last
// worker would start late and hold up the whole pass. Readying a no-op moves it
// to the ordinary run queue.
func flushRunNext() { go func() {}() }

func alignUp(v, align int) int {
	return (v + align - 1) &^ (align - 1)
}

// computeChunks returns the cache-line-aligned chunk size and number of chunks
// for splitting [0, n) across up to workers goroutines.
func computeChunks(n, workers int) (chunk, chunks int) {
	if n <= 0 {
		return 0, 0
	}
	if workers <= 0 {
		workers = runtime.GOMAXPROCS(0)
	}
	if maxWorkers := (n + minParallelChunk - 1) / minParallelChunk; workers > maxWorkers {
		workers = maxWorkers
	}
	if workers <= 1 {
		return n, 1
	}
	chunk = (n + workers - 1) / workers
	if chunk > parallelAlign {
		chunk = alignUp(chunk, parallelAlign)
	}
	chunks = (n + chunk - 1) / chunk
	return chunk, chunks
}

// dispatchRange splits [0, n) into cache-line-aligned contiguous ranges and
// executes run(lo, hi) across up to workers goroutines, running chunk 0 inline
// on the calling goroutine. Uses pool when non-nil and uncontended.
func dispatchRange(pool *Pool, n, workers int, run func(lo, hi int)) {
	chunk, chunks := computeChunks(n, workers)
	if chunks == 0 {
		return
	}
	if chunks == 1 {
		run(0, n)
		return
	}

	if pool != nil && pool.mu.TryLock() {
		if !pool.closed && len(pool.workers) > 0 {
			maxTotal := len(pool.workers) + 1
			if chunks > maxTotal {
				chunk = alignUp((n+maxTotal-1)/maxTotal, parallelAlign)
				chunks = (n + chunk - 1) / chunk
			}
			if chunks <= 1 {
				pool.mu.Unlock()
				run(0, n)
				return
			}
			pool.rangeFn = run
			pool.tasks = nil
			pool.n = n
			pool.chunk = chunk
			pool.rem.Store(int32(chunks))
			pool.publish(chunks)
			run(0, min(chunk, n))
			if pool.rem.Add(-1) != 0 {
				<-pool.done
			}
			pool.rangeFn = nil
			pool.mu.Unlock()
			return
		}
		pool.mu.Unlock()
	}

	// Fallback when no pool is attached or pool is busy (e.g. nested parallelism):
	// spawn chunks-1 goroutines and execute chunk 0 inline on the caller.
	var wg sync.WaitGroup
	for c := 1; c < chunks; c++ {
		lo := c * chunk
		hi := min(lo+chunk, n)
		wg.Go(func() { run(lo, hi) })
	}
	flushRunNext()
	run(0, min(chunk, n))
	wg.Wait()
}

// dispatchTasks runs a slice of independent tasks concurrently. With a pool, the
// caller and each worker start with one task and then claim the remaining ones, so
// a stage may hold more tasks than the pool has workers.
func dispatchTasks(pool *Pool, tasks []func()) {
	n := len(tasks)
	if n == 0 {
		return
	}
	if n == 1 {
		tasks[0]()
		return
	}

	if pool != nil && pool.mu.TryLock() {
		if !pool.closed && len(pool.workers) > 0 {
			active := min(n, len(pool.workers)+1)
			pool.tasks = tasks
			pool.rangeFn = nil
			pool.next.Store(int32(active))
			pool.rem.Store(int32(active))
			pool.publish(active)
			pool.runTasks(0)
			if pool.rem.Add(-1) != 0 {
				<-pool.done
			}
			pool.tasks = nil
			pool.mu.Unlock()
			return
		}
		pool.mu.Unlock()
	}

	var wg sync.WaitGroup
	for i := 1; i < n; i++ {
		fn := tasks[i]
		wg.Go(fn)
	}
	flushRunNext()
	tasks[0]()
	wg.Wait()
}
