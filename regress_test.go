package ecs

import (
	"math/rand/v2"
	"sync/atomic"
	"testing"
)

type ref struct{ P *int }

// Sorting a group must not flag a storage as identity-ordered when only its
// last element happens to line up: prefix [1 2] + tail [0 3] is not in order.
func TestGroupSortDoesNotFakeIdentity(t *testing.T) {
	w := NewWorld()
	var ents []Entity
	for i := range 4 {
		e := w.NewEntity()
		ents = append(ents, e)
		w.Set(e, pos{X: float64(i)})
		w.Set(e, hp{X: float64(i)})
	}
	w.Set(ents[1], vel{})
	w.Set(ents[2], vel{})
	w.Group2[pos, vel]().Sort()

	n := 0
	w.Query2[pos, hp]().Each(func(e Entity, p *pos, h *hp) {
		n++
		if want := float64(e.index()); p.X != want || h.X != want {
			t.Errorf("entity %d got pos %v hp %v", e.index(), p.X, h.X)
		}
	})
	if n != 4 {
		t.Fatalf("visited %d entities, want 4", n)
	}
}

// Destroying the visited entity can knock a probed storage out of identity
// order mid-pass; later entities must still see their own components.
func TestDestroyCurrentWhileProbingIdentity(t *testing.T) {
	setup := func() (*World, []Entity) {
		w := NewWorld()
		var ents []Entity
		for i := range 4 {
			e := w.NewEntity()
			ents = append(ents, e)
			w.Set(e, ref{P: &i})
			w.Set(e, hp{X: float64(i)})
		}
		for _, i := range []int{3, 1, 2, 0} { // visited 0, 2, 1, 3
			w.Set(ents[i], pos{X: float64(i)})
		}
		return w, ents
	}
	check := func(t *testing.T, p *pos, r *ref) {
		t.Helper()
		if r.P == nil || *r.P != int(p.X) {
			t.Errorf("entity %v got a stale component", p.X)
		}
	}

	t.Run("query2", func(t *testing.T) {
		w, ents := setup()
		n := 0
		w.Query2[pos, ref]().Each(func(e Entity, p *pos, r *ref) {
			n++
			check(t, p, r)
			if e == ents[0] {
				w.Destroy(e)
			}
		})
		if n != 4 {
			t.Fatalf("visited %d entities, want 4", n)
		}
	})
	t.Run("query2 swapped", func(t *testing.T) {
		w, ents := setup()
		n := 0
		w.Query2[ref, pos]().Each(func(e Entity, r *ref, p *pos) {
			n++
			check(t, p, r)
			if e == ents[0] {
				w.Destroy(e)
			}
		})
		if n != 4 {
			t.Fatalf("visited %d entities, want 4", n)
		}
	})
	t.Run("query3", func(t *testing.T) {
		w, ents := setup()
		n := 0
		w.Query3[ref, pos, hp]().Each(func(e Entity, r *ref, p *pos, h *hp) {
			n++
			check(t, p, r)
			if h.X != p.X {
				t.Errorf("entity %v got hp %v", p.X, h.X)
			}
			if e == ents[0] {
				w.Destroy(e)
			}
		})
		if n != 4 {
			t.Fatalf("visited %d entities, want 4", n)
		}
	})
}

// TestRandomOpsMatchModel runs random structural changes, sorts, cleans, and
// destroying queries against a plain map model, with and without a group.
func TestRandomOpsMatchModel(t *testing.T) {
	type model struct{ p, v, h float64 } // NaN-free: -1 means "absent"
	for _, grouped := range []bool{false, true} {
		for seed := range uint64(60) {
			rng := rand.New(rand.NewPCG(seed, 99))
			w := NewWorld()
			if grouped {
				w.Group2[pos, vel]()
			}
			ps, vs, hs := w.Storage[pos](), w.Storage[vel](), w.Storage[hp]()
			live := map[Entity]*model{}
			var ents, dead []Entity
			pick := func() Entity { return ents[rng.IntN(len(ents))] }

			for step := range 1500 {
				x := float64(step)
				switch op := rng.IntN(100); {
				case op < 25 || len(ents) == 0:
					e := w.NewEntity()
					ents = append(ents, e)
					live[e] = &model{-1, -1, -1}
				case op < 40:
					e := pick()
					w.Set(e, pos{X: x})
					live[e].p = x
				case op < 55:
					e := pick()
					vs.Set(e, vel{X: x})
					live[e].v = x
				case op < 70:
					e := pick()
					w.Set(e, hp{X: x})
					live[e].h = x
				case op < 74:
					e := pick()
					w.Remove[pos](e)
					live[e].p = -1
				case op < 78:
					e := pick()
					vs.Remove(e)
					live[e].v = -1
				case op < 90:
					i := rng.IntN(len(ents))
					e := ents[i]
					w.Destroy(e)
					delete(live, e)
					dead = append(dead, e)
					ents = append(ents[:i], ents[i+1:]...)
				case op < 92:
					ps.Sort()
				case op < 94:
					hs.Sort()
				case op < 96: // destroy a random third while iterating
					seen := map[Entity]bool{}
					w.Query3[pos, vel, hp]().Each(func(e Entity, p *pos, v *vel, h *hp) {
						if m := live[e]; m == nil || seen[e] || p.X != m.p || v.X != m.v || h.X != m.h {
							t.Fatalf("seed %d step %d: Query3 mismatch on %x", seed, step, e)
						}
						seen[e] = true
						if rng.IntN(3) == 0 {
							w.Destroy(e)
						}
					})
				case op < 99:
					seen := map[Entity]bool{}
					w.Query2[pos, hp]().Each(func(e Entity, p *pos, h *hp) {
						if m := live[e]; m == nil || seen[e] || p.X != m.p || h.X != m.h {
							t.Fatalf("seed %d step %d: Query2 mismatch on %x", seed, step, e)
						}
						seen[e] = true
						if rng.IntN(3) == 0 {
							w.Destroy(e)
						}
					})
				default:
					w.Clean()
				}

				// Sync the model with bulk destroys, then compare everything.
				keep := ents[:0]
				for _, e := range ents {
					if w.Alive(e) {
						keep = append(keep, e)
					} else {
						delete(live, e)
						dead = append(dead, e)
					}
				}
				ents = keep
				if step%50 != 0 {
					continue
				}
				for e, m := range live {
					p, v, h := w.Get[pos](e), vs.Get(e), hs.Get(e)
					if (p != nil) != (m.p >= 0) || (v != nil) != (m.v >= 0) || (h != nil) != (m.h >= 0) ||
						p != nil && p.X != m.p || v != nil && v.X != m.v || h != nil && h.X != m.h {
						t.Fatalf("seed %d step %d: entity %x differs from model", seed, step, e)
					}
				}
				for _, e := range dead {
					if ps.Get(e) != nil || vs.Has(e) || w.Has[hp](e) {
						t.Fatalf("seed %d step %d: dead entity %x has components", seed, step, e)
					}
				}
				n := 0
				for _, m := range live {
					if m.p >= 0 && m.h >= 0 {
						n++
					}
				}
				w.Query2[pos, hp]().Each(func(Entity, *pos, *hp) { n-- })
				if n != 0 {
					t.Fatalf("seed %d step %d: Query2 count off by %d", seed, step, n)
				}
			}
		}
	}
}

// Sorting a sparse population falls back to the comparison sort.
func TestSortSparsePopulation(t *testing.T) {
	w := NewWorld()
	ents := make([]Entity, 50_000)
	for i := range ents {
		ents[i] = w.NewEntity()
	}
	s := w.Storage[pos]()
	for _, i := range []int{49_999, 7, 31_000, 2, 12_345} {
		s.Set(ents[i], pos{X: float64(i)})
	}
	if useSparseSort(len(s.sparse), s.Len()) {
		t.Fatal("expected the comparison sort")
	}
	s.Sort()
	for d, want := range []uint32{2, 7, 12_345, 31_000, 49_999} {
		if got := s.Entities()[d].index(); got != want || s.Dense()[d].X != float64(want) {
			t.Fatalf("slot %d = entity %d, want %d", d, got, want)
		}
	}
}

// A stage may hold more systems than the pool has workers; each runs once.
func TestScheduleMoreSystemsThanWorkers(t *testing.T) {
	w := NewWorld()
	pool := NewPool(3)
	defer pool.Close()
	w.SetPool(pool)
	var runs [20]atomic.Int32
	s := NewSchedule(w)
	for i := range runs {
		s.Add("sys", func() { runs[i].Add(1) }, Reads[pos](w))
	}
	const frames = 500
	for range frames {
		s.Run()
	}
	for i := range runs {
		if n := runs[i].Load(); n != frames {
			t.Fatalf("system %d ran %d times, want %d", i, n, frames)
		}
	}
	if n := testing.AllocsPerRun(100, s.Run); n != 0 {
		t.Fatalf("Run allocates %v times", n)
	}
}
