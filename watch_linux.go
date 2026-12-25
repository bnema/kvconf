package kvconf

import (
	"errors"
	"os"
	"slices"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

// inotify watches directories with Linux inotify. Its descriptor goes
// through the Go runtime poller, so a wait costs no thread and is woken by a
// read deadline.
type inotify struct {
	f  *os.File
	fd int
	// dirs maps a watch descriptor to its directory: several paths when
	// links lead to the same one.
	dirs  map[int32][]string
	masks map[string]uint32 // directory -> events asked for
	add   func(fd int, dir string, mask uint32) (int, error)
	buf   []byte
	woken atomic.Bool
	// names interns event names: the same few files change again and again.
	names map[string]string
}

const movedMask = syscall.IN_CREATE | syscall.IN_DELETE | syscall.IN_MOVED_FROM | syscall.IN_MOVED_TO

const inotifyMask = syscall.IN_CLOSE_WRITE | syscall.IN_MODIFY | syscall.IN_ATTRIB |
	syscall.IN_CREATE | syscall.IN_DELETE | syscall.IN_MOVED_FROM | syscall.IN_MOVED_TO |
	selfMask

// selfMask is for an ancestor that matters only for its own rename: what
// happens inside it wakes nobody.
const selfMask = syscall.IN_DELETE_SELF | syscall.IN_MOVE_SELF | syscall.IN_ONLYDIR

// maskOf asks for no more than t needs: every event wakes the program, and an
// ancestor such as ~/.config is written to all the time.
func maskOf(t *target) uint32 {
	if t.all || len(t.names) > 0 {
		return inotifyMask
	}
	mask := uint32(selfMask)
	if t.next != "" {
		mask |= syscall.IN_CREATE | syscall.IN_MOVED_TO
	}
	if len(t.moved) > 0 {
		mask |= syscall.IN_DELETE
	}
	return mask
}

// needed reports whether t has a purpose other than an ancestor's own rename.
func needed(t *target) bool { return t.all || t.next != "" || len(t.names) > 0 }

func newNative() (backend, error) {
	fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
	if err != nil {
		return nil, os.NewSyscallError("inotify_init1", err)
	}
	return &inotify{
		f:     os.NewFile(uintptr(fd), "inotify"),
		fd:    fd,
		dirs:  map[int32][]string{},
		masks: map[string]uint32{},
		add:   syscall.InotifyAddWatch,
		buf:   make([]byte, 16<<10),
		names: map[string]string{},
	}, nil
}

func (in *inotify) set(targets []*target) (missing bool, err error) {
	masks := make(map[string]uint32, len(targets))
	for _, t := range targets {
		masks[t.dir] = maskOf(t)
	}
	// Keep unchanged watches: removing one queues an IN_IGNORED.
	for wd, dirs := range in.dirs {
		if slices.ContainsFunc(dirs, func(dir string) bool { return masks[dir] != in.masks[dir] }) {
			_, _ = syscall.InotifyRmWatch(in.fd, uint32(wd))
			delete(in.dirs, wd)
		}
	}
	old := in.dirs
	in.dirs, in.masks = make(map[int32][]string, len(targets)), masks
	// Parents first: a directory replaced after its own watch is installed
	// is then reported by the watches above it.
	targets = slices.Clone(targets)
	slices.SortStableFunc(targets, func(a, b *target) int { return len(a.dir) - len(b.dir) })
	allNeeded := !slices.ContainsFunc(targets, func(t *target) bool { return !needed(t) })
	for _, t := range targets {
		// Always add: a directory renamed away and replaced keeps its path
		// but not its inode, and adding returns the watch of the current
		// one (the same descriptor when nothing moved). IN_MASK_ADD: two
		// paths may lead to one directory and want different events.
		mask := masks[t.dir]
		wd, err := in.add(in.fd, t.dir, mask|syscall.IN_MASK_ADD)
		switch {
		case err == nil:
			in.dirs[int32(wd)] = append(in.dirs[int32(wd)], t.dir)
		case errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ENOTDIR):
			missing = true
		case errors.Is(err, syscall.ENOSPC) && needed(t) && (len(old) > 0 || !allNeeded):
			// Out of watches: give up those of the ancestors, which the
			// periodic look replaces, and start again.
			for _, dirs := range [...]map[int32][]string{old, in.dirs} {
				for wd := range dirs {
					_, _ = syscall.InotifyRmWatch(in.fd, uint32(wd))
				}
			}
			clear(in.dirs)
			_, err = in.set(slices.DeleteFunc(targets, func(t *target) bool { return !needed(t) }))
			return true, err
		case needed(t):
			return missing, os.NewSyscallError("inotify_add_watch", err)
		case errors.Is(err, syscall.EACCES):
			// An ancestor this user cannot read, like a /home of mode 711,
			// is not worth a periodic look: others own it.
		default:
			missing = true // out of watches: look again later
		}
	}
	for wd := range old {
		if in.dirs[wd] == nil {
			_, _ = syscall.InotifyRmWatch(in.fd, uint32(wd))
		}
	}
	return missing, nil
}

func (in *inotify) wait(timeout time.Duration, evs []event) ([]event, error) {
	var deadline time.Time
	if timeout >= 0 {
		deadline = time.Now().Add(timeout)
	}
	if err := in.f.SetReadDeadline(deadline); err != nil {
		return evs, err
	}
	if in.woken.Load() {
		return evs, nil
	}
	n, err := in.f.Read(in.buf)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return evs, nil
	}
	if err != nil {
		return evs, err
	}
	for off := 0; off+syscall.SizeofInotifyEvent <= n; {
		ev := (*syscall.InotifyEvent)(unsafe.Pointer(&in.buf[off]))
		size := syscall.SizeofInotifyEvent + int(ev.Len)
		if off+size > n {
			break
		}
		name := in.buf[off+syscall.SizeofInotifyEvent : off+size]
		off += size
		if ev.Mask&syscall.IN_Q_OVERFLOW != 0 {
			evs = append(evs, event{}) // events were lost: check everything
			continue
		}
		dirs, ok := in.dirs[ev.Wd]
		if !ok {
			continue // a watch we removed
		}
		if ev.Mask&(syscall.IN_IGNORED|syscall.IN_DELETE_SELF|syscall.IN_MOVE_SELF) != 0 {
			// The watch follows the inode, not the path: drop it.
			if ev.Mask&syscall.IN_IGNORED == 0 {
				_, _ = syscall.InotifyRmWatch(in.fd, uint32(ev.Wd))
			}
			delete(in.dirs, ev.Wd)
			evs = append(evs, event{})
			continue
		}
		for len(name) > 0 && name[len(name)-1] == 0 {
			name = name[:len(name)-1]
		}
		if len(name) > 0 {
			for _, dir := range dirs {
				evs = append(evs, event{dir: dir, name: in.intern(name), moved: ev.Mask&movedMask != 0})
			}
		}
	}
	return evs, nil
}

// intern returns name as a string without allocating once it was seen.
func (in *inotify) intern(name []byte) string {
	if s, ok := in.names[string(name)]; ok { // no allocation for the lookup
		return s
	}
	s := string(name)
	if len(in.names) < 1024 { // a directory full of churn cannot grow it forever
		in.names[s] = s
	}
	return s
}

func (in *inotify) wake() {
	in.woken.Store(true)
	_ = in.f.SetReadDeadline(time.Now())
}

func (in *inotify) exact() bool { return true }

func (in *inotify) close() error { return in.f.Close() }
