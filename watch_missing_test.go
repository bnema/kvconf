package kvconf

import (
	"context"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// spy wraps a backend: it records what the watcher asks for, and changes the
// file system or injects events at exact points.
type spy struct {
	backend
	beforeSet func(n int) // n counts the calls of set, from 1
	inject    chan event  // returned by the next wait, after a wake

	mu    sync.Mutex
	state spyState
	news  chan struct{} // capacity 1: state changed
}

type spyState struct {
	sets    int
	waiting bool          // a wait is in progress
	timeout time.Duration // of the last wait
	files   []string      // watched files, or directories in Dir mode
	next    []string      // missing directories waited for
}

func (s *spy) update(f func(st *spyState)) {
	s.mu.Lock()
	f(&s.state)
	s.mu.Unlock()
	select {
	case s.news <- struct{}{}:
	default:
	}
}

func (s *spy) set(targets []*target) (bool, error) {
	n := 0
	s.update(func(st *spyState) {
		st.sets++
		n = st.sets
		st.files, st.next = nil, nil
		for _, t := range targets {
			for _, name := range t.names {
				st.files = append(st.files, filepath.Join(t.dir, name))
			}
			if t.all {
				st.files = append(st.files, t.dir)
			}
			if t.next != "" {
				st.next = append(st.next, filepath.Join(t.dir, t.next))
			}
		}
	})
	if s.beforeSet != nil {
		s.beforeSet(n)
	}
	return s.backend.set(targets)
}

func (s *spy) wait(timeout time.Duration, evs []event) ([]event, error) {
	s.update(func(st *spyState) { st.waiting, st.timeout = true, timeout })
	defer s.update(func(st *spyState) { st.waiting = false })
	select {
	case ev := <-s.inject:
		return append(evs, ev), nil
	default:
	}
	return s.backend.wait(timeout, evs)
}

// lateWait is enough for a step that relies on the periodic look.
const lateWait = 2*retryMissing + 3*time.Second

// until blocks until the watcher waits in a state that ok accepts. On an
// exact backend no periodic look can have helped.
func (s *spy) until(t *testing.T, why string, ok func(st spyState) bool) spyState {
	t.Helper()
	if s.exact() {
		return s.untilWithin(t, why, fastWait, ok)
	}
	return s.untilWithin(t, why, lateWait, ok)
}

func (s *spy) untilWithin(t *testing.T, why string, limit time.Duration, ok func(st spyState) bool) spyState {
	t.Helper()
	deadline := time.After(limit)
	for {
		s.mu.Lock()
		st := s.state
		s.mu.Unlock()
		if st.waiting && ok(st) {
			return st
		}
		select {
		case <-s.news:
		case <-deadline:
			t.Fatalf("%s: not reached within %v, last state %+v", why, limit, st)
		}
	}
}

// untilMissing blocks until the watcher waits for the missing directory rel,
// in the end without a timer on an exact backend (a lost ancestor is looked
// for once more), and with a periodic look on the others.
func (s *spy) untilMissing(e *watchEnv, rel string) {
	e.t.Helper()
	missing := func(st spyState) bool {
		return slices.ContainsFunc(st.next, func(p string) bool {
			return normName(p) == normName(filepath.Join(e.dir, rel))
		})
	}
	s.until(e.t, "waiting for "+rel, missing)
	s.untilWithin(e.t, "waiting for "+rel+", timer", lateWait, func(st spyState) bool {
		return missing(st) && (st.timeout < 0) == s.exact()
	})
}

// untilWatched blocks until nothing is missing, rel is watched and the
// watcher waits without a timer.
func (s *spy) untilWatched(e *watchEnv, rel string) {
	e.t.Helper()
	watched := func(st spyState) bool {
		return len(st.next) == 0 && slices.ContainsFunc(st.files, func(p string) bool {
			return normName(p) == normName(filepath.Join(e.dir, rel))
		})
	}
	s.until(e.t, "watching "+rel, watched)
	s.untilWithin(e.t, "watching "+rel+", timer", lateWait, func(st spyState) bool {
		return watched(st) && st.timeout < 0
	})
}

// startSpy runs the watcher on a spied backend until the test ends.
func startSpy(e *watchEnv, bc backendCase, dir bool, beforeSet func(n int)) *spy {
	e.t.Helper()
	var b backend = newPoller(bc.poll)
	if bc.poll == 0 {
		var err error
		b, err = newNative()
		must(e.t, err)
	}
	return startSpyOn(e, b, dir, beforeSet)
}

func startSpyOn(e *watchEnv, b backend, dir bool, beforeSet func(n int)) *spy {
	e.t.Helper()
	s := &spy{backend: b, beforeSet: beforeSet, inject: make(chan event, 1), news: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	ready := make(chan struct{})
	go func() {
		errc <- watch(ctx, s, e.path, WatchOptions{Dir: dir, Debounce: -1, Ready: ready}, e.out)
	}()
	e.t.Cleanup(func() {
		cancel()
		if err := <-errc; err != nil {
			e.t.Errorf("watch: %v", err)
		}
	})
	select {
	case <-ready:
	case err := <-errc:
		errc <- nil
		e.t.Fatalf("watch: %v", err)
	}
	return s
}

func newWatchEnv(t *testing.T, rel string) *watchEnv {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir()) // macOS: /var is a link
	must(t, err)
	return &watchEnv{t: t, dir: dir, path: filepath.Join(dir, rel), out: make(chan struct{}, 1)}
}

func (e *watchEnv) mkdir(rel string) {
	e.t.Helper()
	must(e.t, os.MkdirAll(filepath.Join(e.dir, rel), 0o700))
}

func (e *watchEnv) rename(from, to string) {
	e.t.Helper()
	must(e.t, os.Rename(filepath.Join(e.dir, from), filepath.Join(e.dir, to)))
}

func (e *watchEnv) remove(rel string) {
	e.t.Helper()
	must(e.t, os.RemoveAll(filepath.Join(e.dir, rel)))
}

// While a directory is missing the watcher waits without a timer where the
// backend is exact, and no way of creating the directory is missed.
func TestWatchMissing(t *testing.T) {
	tests := []struct {
		name string
		rel  string // watched path
		dir  bool
		// unix: Windows refuses to rename or replace a directory in use.
		unix  bool
		setup func(e *watchEnv)
		// next is the missing directory waited for first.
		next  string
		steps func(e *watchEnv, s *spy)
		// watched is watched at the end; empty means rel.
		watched string
	}{
		{
			name:  "one level",
			rel:   "a/config",
			next:  "a",
			steps: func(e *watchEnv, _ *spy) { e.mkdir("a") },
		},
		{
			name: "level by level",
			rel:  "a/b/c/config",
			next: "a",
			steps: func(e *watchEnv, s *spy) {
				e.mkdir("a")
				s.untilMissing(e, "a/b")
				e.mkdir("a/b")
				s.untilMissing(e, "a/b/c")
				e.mkdir("a/b/c")
			},
		},
		{
			name:  "all levels at once",
			rel:   "a/b/c/d/e/config",
			next:  "a",
			steps: func(e *watchEnv, _ *spy) { e.mkdir("a/b/c/d/e") },
		},
		{
			name:  "a ready tree renamed into place",
			rel:   "a/b/c/config",
			setup: func(e *watchEnv) { e.write("ready/b/c/config", "a = 1\n") },
			next:  "a",
			steps: func(e *watchEnv, _ *spy) { e.rename("ready", "a") },
		},
		{
			name: "a file takes the name first",
			rel:  "a/config",
			next: "a",
			steps: func(e *watchEnv, s *spy) {
				e.write("a", "")
				s.untilMissing(e, "a")
				e.remove("a")
				e.mkdir("a")
			},
		},
		{
			name:  "directory mode",
			rel:   "a/scripts",
			dir:   true,
			next:  "a",
			steps: func(e *watchEnv, _ *spy) { e.mkdir("a/scripts") },
		},
		{
			name:  "ancestor renamed and created again",
			rel:   "top/x/a/config",
			unix:  true,
			setup: func(e *watchEnv) { e.mkdir("top/x") },
			next:  "top/x/a",
			steps: func(e *watchEnv, _ *spy) {
				e.rename("top/x", "top/old")
				e.mkdir("top/x/a")
			},
		},
		{
			name:  "higher ancestor renamed and created again",
			rel:   "top/x/y/a/config",
			unix:  true,
			setup: func(e *watchEnv) { e.mkdir("top/x/y") },
			next:  "top/x/y/a",
			steps: func(e *watchEnv, _ *spy) {
				e.rename("top", "old")
				e.mkdir("top/x/y/a")
			},
		},
		{
			name:  "ancestor removed and created again",
			rel:   "top/x/a/config",
			unix:  true,
			setup: func(e *watchEnv) { e.mkdir("top/x") },
			next:  "top/x/a",
			steps: func(e *watchEnv, s *spy) {
				e.remove("top")
				s.untilMissing(e, "top")
				e.mkdir("top/x/a")
			},
		},
		{
			// Like a shell whose working directory is removed: Linux says
			// nothing in the directory itself until it is closed.
			name:  "ancestor removed while open and created again",
			rel:   "top/x/a/config",
			unix:  true,
			setup: func(e *watchEnv) { e.mkdir("top/x") },
			next:  "top/x/a",
			steps: func(e *watchEnv, _ *spy) {
				f, err := os.Open(filepath.Join(e.dir, "top/x"))
				must(e.t, err)
				e.t.Cleanup(func() { f.Close() })
				e.remove("top/x")
				e.mkdir("top/x/a")
			},
		},
		{
			name:    "target of a dangling file link",
			rel:     "config",
			setup:   func(e *watchEnv) { e.symlink("far/dot/config", "config") },
			next:    "far",
			steps:   func(e *watchEnv, _ *spy) { e.mkdir("far/dot") },
			watched: "far/dot/config",
		},
		{
			name:    "target of a dangling directory link",
			rel:     "a/b/config",
			setup:   func(e *watchEnv) { e.symlink("far/dot", "a") },
			next:    "far",
			steps:   func(e *watchEnv, _ *spy) { e.mkdir("far/dot/b") },
			watched: "far/dot/b/config",
		},
		{
			name: "dangling link appears then its target",
			rel:  "a/config",
			next: "a",
			steps: func(e *watchEnv, s *spy) {
				e.symlink("far", "a")
				s.untilMissing(e, "far")
				e.mkdir("far")
			},
			watched: "far/config",
		},
		{
			name: "dangling link retargeted",
			rel:  "a/config",
			setup: func(e *watchEnv) {
				e.mkdir("there")
				e.symlink("far", "a")
			},
			next:    "far",
			steps:   func(e *watchEnv, _ *spy) { e.symlink("there", "a") },
			watched: "there/config",
		},
		{
			// Two paths, "d" and "real", lead to the directory that holds
			// both the link and its missing target.
			name: "dangling link in a linked directory",
			rel:  "d/a/config",
			setup: func(e *watchEnv) {
				e.mkdir("real")
				e.symlink("real", "d")
				e.symlink("d/far", "real/a")
			},
			next:    "real/far",
			steps:   func(e *watchEnv, _ *spy) { e.mkdir("real/far") },
			watched: "real/far/config",
		},
		{
			name: "directory mode through a dangling link",
			rel:  "scripts",
			dir:  true,
			setup: func(e *watchEnv) {
				e.mkdir("top")
				e.symlink("top/far", "scripts")
			},
			steps: func(e *watchEnv, _ *spy) { e.mkdir("top/far") },
		},
	}
	for _, bc := range backends() {
		for _, tt := range tests {
			t.Run(bc.name+"/"+tt.name, func(t *testing.T) {
				if tt.unix && runtime.GOOS == "windows" {
					t.Skip("a directory in use cannot be replaced")
				}
				t.Parallel()
				e := newWatchEnv(t, tt.rel)
				if tt.setup != nil {
					tt.setup(e)
				}
				s := startSpy(e, bc, tt.dir, nil)
				if tt.next != "" {
					s.untilMissing(e, tt.next)
				} else {
					s.until(t, "idle", func(st spyState) bool { return len(st.next) > 0 && (st.timeout < 0) == s.exact() })
				}
				tt.steps(e, s)
				if tt.watched == "" {
					tt.watched = tt.rel
				}
				s.untilWatched(e, tt.watched)
			})
		}
	}
}

// What changes between the look at the directories and the installation of
// the watches sends no event, and is seen all the same.
func TestWatchMissingRace(t *testing.T) {
	tests := []struct {
		name  string
		unix  bool
		setup func(e *watchEnv)
		// race runs before the n-th installation of the watches.
		race func(e *watchEnv, n int)
	}{
		{
			name: "created",
			race: func(e *watchEnv, n int) {
				if n == 1 {
					e.mkdir("top/a/b")
				}
			},
		},
		{
			name: "created level by level",
			race: func(e *watchEnv, n int) {
				if dirs := []string{"top", "top/a", "top/a/b"}; n <= len(dirs) {
					e.mkdir(dirs[n-1])
				}
			},
		},
		{
			name:  "ancestor removed then created",
			setup: func(e *watchEnv) { e.mkdir("top/a") },
			race: func(e *watchEnv, n int) {
				switch n {
				case 1:
					e.remove("top")
				case 2:
					e.mkdir("top/a/b")
				}
			},
		},
		{
			name:  "ancestor replaced",
			setup: func(e *watchEnv) { e.mkdir("top/a") },
			race: func(e *watchEnv, n int) {
				if n == 1 {
					e.rename("top", "old")
					e.mkdir("top/a/b")
				}
			},
		},
	}
	for _, bc := range backends() {
		for _, tt := range tests {
			t.Run(bc.name+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				e := newWatchEnv(t, "top/a/b/config")
				if tt.setup != nil {
					tt.setup(e)
				}
				s := startSpy(e, bc, false, func(n int) { tt.race(e, n) })
				s.untilWatched(e, "top/a/b/config")
			})
		}
	}
}

// The ancestors of a directory that has just appeared may still be moving:
// they are looked at once more, then never again.
func TestWatchAppeared(t *testing.T) {
	watching := func(st spyState) bool { return len(st.next) == 0 && len(st.files) > 0 }
	for _, bc := range backends() {
		t.Run(bc.name+"/one look then no timer", func(t *testing.T) {
			t.Parallel()
			e := newWatchEnv(t, "a/config")
			s := startSpy(e, bc, false, nil)
			if !s.exact() {
				t.Skip("this backend always looks again")
			}
			s.untilMissing(e, "a")
			e.mkdir("a")
			first := s.until(t, "watching with a look planned", func(st spyState) bool {
				return watching(st) && st.timeout > 0
			})
			last := s.untilWithin(t, "watching without a timer", lateWait, func(st spyState) bool {
				return watching(st) && st.timeout < 0
			})
			if last.sets != first.sets+1 {
				t.Fatalf("watches installed %d more times, want 1", last.sets-first.sets)
			}
		})
		t.Run(bc.name+"/created while the watches are installed", func(t *testing.T) {
			t.Parallel()
			e := newWatchEnv(t, "a/config")
			s := startSpy(e, bc, false, func(n int) {
				if n == 1 {
					e.mkdir("a")
				}
			})
			if s.exact() {
				s.until(t, "watching with a look planned", func(st spyState) bool {
					return watching(st) && st.timeout > 0
				})
			}
		})
		t.Run(bc.name+"/replaced from above", func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("a directory in use cannot be replaced")
			}
			t.Parallel()
			e := newWatchEnv(t, "a/b/config")
			s := startSpy(e, bc, false, nil)
			s.untilMissing(e, "a")
			e.mkdir("a/b")
			s.until(t, "watching", watching)
			select {
			case <-e.out: // the creation, already reported
			default:
			}
			var seen atomic.Value
			go e.follow(&seen)
			e.rename("a", "old")
			e.write("a/b/config", "last")
			e.expectSeen(&seen, "last")
		})
	}
}

// follow reads the file at each report, like a program that reloads it.
func (e *watchEnv) follow(seen *atomic.Value) {
	for {
		select {
		case <-e.out:
			if b, err := os.ReadFile(e.path); err == nil {
				seen.Store(string(b))
			}
		case <-e.t.Context().Done():
			return
		}
	}
}

func (e *watchEnv) expectSeen(seen *atomic.Value, want string) {
	e.t.Helper()
	for deadline := time.Now().Add(lateWait); seen.Load() != want; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			e.t.Fatalf("last content seen %v, want %q", seen.Load(), want)
		}
	}
}

// Whatever happens to the directories while they appear, the last content
// written is seen. All the trees share one timeline, shorter than
// retryMissing, to keep the test short.
func TestWatchAppearedRandom(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a directory in use cannot be replaced")
	}
	const trees, steps = 40, 12
	for _, bc := range backends() {
		t.Run(bc.name, func(t *testing.T) {
			t.Parallel()
			rng := rand.New(rand.NewPCG(1, 2))
			envs := make([]*watchEnv, trees)
			seen := make([]atomic.Value, trees)
			for i := range envs {
				envs[i] = newWatchEnv(t, "a/b/config")
				startSpy(envs[i], bc, false, nil)
				go envs[i].follow(&seen[i])
			}
			for step := range steps {
				for _, e := range envs {
					switch rng.IntN(5) {
					case 0:
						e.mkdir("a")
					case 1:
						e.mkdir("a/b")
					case 2, 3:
						// Fails when there is nothing to move, like a user's.
						from := []string{"a", "a/b"}[rng.IntN(2)]
						_ = os.Rename(filepath.Join(e.dir, from), filepath.Join(e.dir, "old"+strconv.Itoa(step)))
					case 4:
						e.write("a/b/config", strconv.Itoa(step))
					}
				}
				time.Sleep(time.Duration(rng.IntN(100)) * time.Millisecond)
			}
			for _, e := range envs {
				e.write("a/b/config", "last")
			}
			for i, e := range envs {
				e.expectSeen(&seen[i], "last")
			}
		})
	}
}

// What an exact backend cannot see keeps the periodic look.
func TestWatchMissingRetries(t *testing.T) {
	retries := func(st spyState) bool { return st.timeout > 0 }
	for _, bc := range backends() {
		t.Run(bc.name+"/unstable directory", func(t *testing.T) {
			t.Parallel()
			e := newWatchEnv(t, "a/config")
			s := startSpy(e, bc, false, func(n int) {
				if n > maxInstalls {
					return
				}
				if n%2 == 1 {
					e.mkdir("a")
				} else {
					e.remove("a")
				}
			})
			if s.exact() {
				st := s.until(t, "retry", retries)
				if st.sets < maxInstalls {
					t.Fatalf("watches installed %d times, want at least %d", st.sets, maxInstalls)
				}
			}
		})
		t.Run(bc.name+"/lost events", func(t *testing.T) {
			t.Parallel()
			e := newWatchEnv(t, "a/config")
			s := startSpy(e, bc, false, nil)
			s.untilMissing(e, "a")
			s.inject <- event{}
			// This write only ends the current wait where there is no timer.
			e.write("other", "")
			s.until(t, "retry", func(st spyState) bool { return st.sets > 1 && retries(st) })
			s.untilMissing(e, "a") // one more look is enough
		})
		t.Run(bc.name+"/unsearchable ancestor", func(t *testing.T) {
			if runtime.GOOS == "windows" || os.Getuid() == 0 {
				t.Skip("needs directory permissions")
			}
			t.Parallel()
			e := newWatchEnv(t, "top/a/config")
			e.mkdir("top/a")
			top := filepath.Join(e.dir, "top")
			must(t, os.Chmod(top, 0o400))
			t.Cleanup(func() { _ = os.Chmod(top, 0o700) })
			startSpy(e, bc, false, nil).until(t, "retry", retries)
		})
		t.Run(bc.name+"/link climbing out of a link", func(t *testing.T) {
			t.Parallel()
			e := newWatchEnv(t, "a/config")
			if err := os.Symlink(filepath.FromSlash("l/../far"), filepath.Join(e.dir, "a")); err != nil {
				t.Skip("symlinks unavailable:", err)
			}
			startSpy(e, bc, false, nil).until(t, "retry", retries)
		})
	}
}
