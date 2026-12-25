package kvconf

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
)

// limitedInotify refuses a new watch past limit, like the kernel past
// fs.inotify.max_user_watches.
func limitedInotify(t *testing.T, limit *atomic.Int32) *inotify {
	t.Helper()
	b, err := newNative()
	must(t, err)
	in := b.(*inotify)
	in.add = func(fd int, dir string, mask uint32) (int, error) {
		before := countWatches(t, fd)
		wd, err := syscall.InotifyAddWatch(fd, dir, mask)
		if err == nil && countWatches(t, fd) > max(before, int(limit.Load())) {
			_, _ = syscall.InotifyRmWatch(fd, uint32(wd))
			return -1, syscall.ENOSPC
		}
		return wd, err
	}
	return in
}

func countWatches(t *testing.T, fd int) int {
	f, err := os.Open(fmt.Sprintf("/proc/self/fdinfo/%d", fd))
	if err != nil {
		t.Errorf("count watches: %v", err)
		return 0
	}
	defer f.Close()
	n := 0
	for sc := bufio.NewScanner(f); sc.Scan(); {
		if strings.HasPrefix(sc.Text(), "inotify ") {
			n++
		}
	}
	return n
}

// When the system runs out of watches, those of the ancestors give way to the
// one that is needed, and the periodic look replaces them.
func TestWatchFewWatches(t *testing.T) {
	for n := int32(1); n <= 3; n++ {
		t.Run(fmt.Sprintf("limit %d", n), func(t *testing.T) {
			t.Parallel()
			e := newWatchEnv(t, "w/x/y/z/a/config")
			e.mkdir("w/x/y/z")
			var limit atomic.Int32
			limit.Store(n)
			s := startSpyOn(e, limitedInotify(t, &limit), false, nil)
			s.until(t, "periodic look", func(st spyState) bool { return len(st.next) == 1 && st.timeout > 0 })
			e.mkdir("w/x/y/z/a")
			s.untilWatched(e, "w/x/y/z/a/config")
			e.settle()
			e.write("w/x/y/z/a/config", "a = 1\n")
			e.expectChange("a write")
		})
	}
	t.Run("watches available again", func(t *testing.T) {
		t.Parallel()
		e := newWatchEnv(t, "a/config")
		var limit atomic.Int32
		limit.Store(1)
		s := startSpyOn(e, limitedInotify(t, &limit), false, nil)
		s.until(t, "periodic look", func(st spyState) bool { return st.timeout > 0 })
		limit.Store(1000)
		s.untilMissing(e, "a")
	})
	t.Run("not even the needed one", func(t *testing.T) {
		t.Parallel()
		e := newWatchEnv(t, "a/config")
		in := limitedInotify(t, new(atomic.Int32))
		err := watch(t.Context(), in, filepath.Join(e.dir, "a/config"), WatchOptions{}, e.out)
		if !errors.Is(err, syscall.ENOSPC) {
			t.Fatalf("got %v, want ENOSPC", err)
		}
	})
}
