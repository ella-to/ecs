package ecs

// Access declares how a system accesses component storages in a Schedule.
// Build Access values with Reads, Writes, or Exclusive.
type Access struct {
	id        uint32
	write     bool
	exclusive bool
}

// Reads declares that a system only reads component type T. Multiple systems
// that read the same component type may execute in parallel.
func Reads[T any](w *World) Access {
	return Access{id: w.Storage[T]().storageID()}
}

// Writes declares that a system mutates component type T in place (e.g. via
// query pointers or slices). No other reader or writer of T runs concurrently.
func Writes[T any](w *World) Access {
	return Access{id: w.Storage[T]().storageID(), write: true}
}

// Exclusive declares that a system performs structural changes (NewEntity,
// Destroy, adding/removing components, FlushEvents, Clean) and must run alone
// in its own stage.
func Exclusive() Access {
	return Access{exclusive: true}
}

type bitset []uint64

func (b *bitset) set(id uint32) {
	word := int(id / 64)
	if word >= len(*b) {
		grown := make([]uint64, word+1)
		copy(grown, *b)
		*b = grown
	}
	(*b)[word] |= 1 << (id % 64)
}

func (b bitset) intersects(other bitset) bool {
	n := min(len(b), len(other))
	for i := range n {
		if (b[i] & other[i]) != 0 {
			return true
		}
	}
	return false
}

type scheduledSystem struct {
	name      string
	fn        func()
	reads     bitset
	writes    bitset
	exclusive bool
	stage     int
}

func (a *scheduledSystem) conflicts(b *scheduledSystem) bool {
	if a.exclusive || b.exclusive {
		return true
	}
	return a.writes.intersects(b.writes) ||
		a.writes.intersects(b.reads) ||
		b.writes.intersects(a.reads)
}

type scheduleStage struct {
	names []string
	fns   []func()
}

// Schedule compiles a set of systems and their declared component accesses
// into parallel execution stages. Systems whose component accesses do not
// conflict execute concurrently across CPU cores; conflicting systems preserve
// their registration order.
//
// Build the schedule once at startup and call Run every frame (zero
// allocations per frame). If the World has a Pool attached (World.SetPool),
// Run dispatches parallel stages through it.
type Schedule struct {
	w       *World
	systems []scheduledSystem
	stages  []scheduleStage
	dirty   bool
}

// NewSchedule creates an empty Schedule bound to w.
func NewSchedule(w *World) *Schedule {
	return &Schedule{w: w}
}

// Add registers a system with its declared component accesses. Systems without
// any access declarations are treated as Exclusive for safety.
func (s *Schedule) Add(name string, fn func(), access ...Access) {
	sys := scheduledSystem{
		name: name,
		fn:   fn,
	}
	if len(access) == 0 {
		sys.exclusive = true
	} else {
		for _, a := range access {
			if a.exclusive {
				sys.exclusive = true
			} else if a.write {
				sys.writes.set(a.id)
			} else {
				sys.reads.set(a.id)
			}
		}
	}
	s.systems = append(s.systems, sys)
	s.dirty = true
}

// Build compiles registered systems into parallel stages. Run calls Build
// automatically if needed, so calling Build explicitly is optional.
func (s *Schedule) Build() {
	s.stages = s.stages[:0]
	for i := range s.systems {
		cur := &s.systems[i]
		earliest := 0
		for j := range i {
			if s.systems[j].conflicts(cur) {
				if next := s.systems[j].stage + 1; next > earliest {
					earliest = next
				}
			}
		}
		cur.stage = earliest
		for len(s.stages) <= earliest {
			s.stages = append(s.stages, scheduleStage{})
		}
		s.stages[earliest].names = append(s.stages[earliest].names, cur.name)
		s.stages[earliest].fns = append(s.stages[earliest].fns, cur.fn)
	}
	s.dirty = false
}

// Stages returns the compiled stage plan as slices of system names, useful for
// verifying or logging parallel execution layout.
func (s *Schedule) Stages() [][]string {
	if s.dirty {
		s.Build()
	}
	out := make([][]string, len(s.stages))
	for i, st := range s.stages {
		cp := make([]string, len(st.names))
		copy(cp, st.names)
		out[i] = cp
	}
	return out
}

// Run executes all stages in order, running systems within each stage in
// parallel. Steady-state calls allocate nothing.
func (s *Schedule) Run() {
	if s.dirty {
		s.Build()
	}
	pool := s.w.pool
	for i := range s.stages {
		dispatchTasks(pool, s.stages[i].fns)
	}
}
