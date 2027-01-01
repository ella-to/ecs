package ecs

import (
	"fmt"
	"math/rand/v2"
	"testing"
)

// A world that was restored, or loaded on another machine, has to go on exactly
// like the original. That includes the order queries visit entities in, which
// depends on internal flags and on what fn destroys along the way.
func TestCopiesKeepBehavingAlike(t *testing.T) {
	type a struct{ V int }
	type b struct{ V int }
	type c struct{ V int }
	type peer struct {
		w     *World
		snap  Snapshot
		trace []string
		made  []Entity // may be dead by now
	}
	for _, grouped := range []bool{false, true} {
		t.Run(fmt.Sprintf("grouped=%t", grouped), func(t *testing.T) {
			setup := func() *peer {
				w := NewWorld()
				w.Storage[a]()
				w.Storage[b]()
				w.Storage[c]()
				if grouped {
					w.Group2[a, b]()
				}
				return &peer{w: w}
			}
			step := func(p *peer, seed uint64) {
				r := rand.New(rand.NewPCG(seed, 1))
				w := p.w
				visit := func(e Entity, name string, v ...int) {
					p.trace = append(p.trace, fmt.Sprint(name, e, v))
					if r.IntN(8) == 0 {
						w.Destroy(e)
					}
				}
				pick := func() (Entity, bool) {
					if len(p.made) == 0 {
						return Entity(0), false
					}
					e := p.made[r.IntN(len(p.made))]
					return e, w.Alive(e)
				}
				for range 12 {
					switch r.IntN(10) {
					case 0, 1, 2, 3:
						e, kinds := w.NewEntity(), r.IntN(8)
						p.made = append(p.made, e)
						if kinds&1 != 0 {
							w.Set(e, a{r.Int()})
						}
						if kinds&2 != 0 {
							w.Set(e, b{r.Int()})
						}
						if kinds&4 != 0 {
							w.Set(e, c{r.Int()})
						}
					case 4:
						if e, ok := pick(); ok {
							w.Remove[a](e)
						}
					case 5:
						if e, ok := pick(); ok {
							w.Set(e, c{r.Int()})
						}
					case 6:
						if r.IntN(3) == 0 { // empty a storage one by one
							w.Query[c]().Each(func(e Entity, _ *c) { w.Remove[c](e) })
						}
					case 7:
						w.Query2[a, b]().Each(func(e Entity, x *a, y *b) { visit(e, "ab", x.V, y.V) })
					case 8:
						w.Query2[b, c]().Each(func(e Entity, x *b, y *c) { visit(e, "bc", x.V, y.V) })
						w.Query3[a, b, c]().Each(func(e Entity, x *a, y *b, z *c) { visit(e, "abc", x.V, y.V, z.V) })
					case 9:
						w.Storage[c]().Sort()
					}
				}
			}
			for seed := range uint64(150) {
				original, rewound, loaded := setup(), setup(), setup()
				at := int(seed % 25) // early ones still have storages in entity order
				for tick := range at {
					step(original, seed<<8|uint64(tick))
					step(rewound, seed<<8|uint64(tick))
				}
				rewound.w.Snapshot(&rewound.snap)
				for tick := range 7 { // a wrong guess
					step(rewound, 1<<40|seed<<8|uint64(tick))
				}
				rewound.w.Restore(&rewound.snap)
				if err := loaded.w.LoadState(original.w.AppendState(nil)); err != nil {
					t.Fatal(err)
				}
				original.trace, rewound.trace = nil, nil
				rewound.made = append([]Entity(nil), original.made...)
				loaded.made = append([]Entity(nil), original.made...)
				for tick := at; tick < at+20; tick++ {
					for _, p := range []*peer{original, rewound, loaded} {
						step(p, seed<<8|uint64(tick))
					}
					want := original.w.Checksum()
					for name, p := range map[string]*peer{"rewound": rewound, "loaded": loaded} {
						if got := p.w.Checksum(); got != want || fmt.Sprint(p.trace) != fmt.Sprint(original.trace) {
							t.Fatalf("seed %d: the %s world went its own way at tick %d (copied at %d)", seed, name, tick, at)
						}
					}
					original.trace, rewound.trace, loaded.trace = original.trace[:0], rewound.trace[:0], loaded.trace[:0]
				}
			}
		})
	}
}

// Empty storages are left out of the saved state, so one that was emptied must
// not remember that its entities were out of order: the other side cannot know.
func TestEmptiedStorageIsLikeNew(t *testing.T) {
	type a struct{ V int }
	w, other := NewWorld(), NewWorld()
	other.Storage[a]()
	first, second := w.NewEntity(), w.NewEntity()
	w.Set(second, a{}) // out of order
	w.Remove[a](second)
	if err := other.LoadState(w.AppendState(nil)); err != nil {
		t.Fatal(err)
	}
	w.Set(first, a{1})
	other.Set(first, a{1})
	if w.Checksum() != other.Checksum() {
		t.Error("the loaded world differs")
	}
}
