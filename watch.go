package kvconf

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

// DefaultDebounce is the quiet time Watch waits for after a change.
const DefaultDebounce = 100 * time.Millisecond

// retryMissing is how often a missing directory is looked for again, when
// its creation may go unseen.
const retryMissing = 2 * time.Second

// maxInstalls bounds how often the watches are installed in a row while the
// directories keep changing. Past it, the next look is after retryMissing.
const maxInstalls = 5

// WatchOptions controls Watch.
type WatchOptions struct {
	// Debounce is the quiet time after a change before it is reported:
	// every write restarts it, so a file is never read half written. 0
	// means DefaultDebounce; a negative value reports each change at once.
	Debounce time.Duration
	// Dir watches every file directly inside the path, a directory, instead
	// of the path itself. Hidden files (".swp") and backups ("~") are
	// ignored and subdirectories are not watched.
	Dir bool
	// Poll, when positive, checks the files at this interval instead of
	// using the native OS notifications. Native watching also falls back to
	// polling every second where it is not available.
	Poll time.Duration
	// Ready, when not nil, is closed once the watches are installed: a
	// change after that point is reported.
	Ready chan<- struct{}
}

func (o *WatchOptions) debounce() time.Duration {
	switch {
	case o.Debounce == 0:
		return DefaultDebounce
	case o.Debounce < 0:
		return 0
	}
	return o.Debounce
}

// Watch reports on out each time the file at path changes, is created,
// replaced or removed, once it has been quiet for the debounce time. It
// watches the parent directory, so editors that save by renaming a new file
// over the old one are seen. It follows symlinks and watches each link of
// the chain, so a dotfile-managed config is seen at its target and a
// retargeted link is followed.
//
// A missing directory is waited for. On Linux its closest existing ancestor
// reports the creation, so an idle Watch never wakes up; the directory is
// looked for every 2 seconds only while something hides it from inotify, such
// as an ancestor that cannot be searched or a lack of inotify watches, and
// once more after it appeared. The other systems look every 2 seconds until
// it appears. Changes that inotify does not report (made by another host on a
// network file system, or by a mount) need Poll.
//
// The send never blocks: give out a buffer of 1, and a pending value already
// means "changed". Watch returns nil when ctx ends, or an error when the OS
// refuses to watch.
func Watch(ctx context.Context, path string, opts WatchOptions, out chan<- struct{}) error {
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	var b backend
	if opts.Poll > 0 {
		b = newPoller(opts.Poll)
	} else if b, err = newNative(); err != nil {
		return err
	}
	return watch(ctx, b, path, opts, out)
}

// watch is Watch on the backend b, which it closes.
func watch(ctx context.Context, b backend, path string, opts WatchOptions, out chan<- struct{}) error {
	defer b.close() //nolint:errcheck // nothing to report once watching ends
	stop := context.AfterFunc(ctx, b.wake)
	defer stop()

	w := &watcher{path: path, dir: opts.Dir, exact: b.exact(), stamps: map[string]stamp{}}
	again, _, err := w.rewatchChanged(b)
	if err != nil {
		return err
	}
	if opts.Ready != nil {
		close(opts.Ready)
	}
	debounce := opts.debounce()
	var pending, retry time.Time
	if again {
		retry = time.Now().Add(retryMissing)
	}
	var evs []event
	for ctx.Err() == nil {
		timeout := time.Duration(-1)
		for _, t := range [...]time.Time{pending, retry} {
			if !t.IsZero() {
				if d := max(time.Until(t), 0); timeout < 0 || d < timeout {
					timeout = d
				}
			}
		}
		if evs, err = b.wait(timeout, evs[:0]); err != nil {
			return err
		}
		relevant, rewatch, recheck := w.classify(evs)
		now := time.Now()
		if !retry.IsZero() && !now.Before(retry) {
			rewatch, retry = true, time.Time{}
		}
		if recheck && retry.IsZero() {
			// A removed directory may linger, unreported, until its last
			// handle closes (Windows): look once more later.
			retry = now.Add(retryMissing)
		}
		if rewatch {
			changed := false
			if again, changed, err = w.rewatchChanged(b); err != nil {
				return err
			}
			relevant = relevant || changed
			if again && retry.IsZero() {
				retry = now.Add(retryMissing)
			}
		}
		if relevant {
			pending = now.Add(debounce)
		}
		if !pending.IsZero() && !now.Before(pending) {
			pending = time.Time{}
			// Record what is reported, so a later rewatch does not report
			// the same change again.
			for _, t := range w.targets {
				w.stampsChanged(t)
			}
			select {
			case out <- struct{}{}:
			default:
			}
		}
	}
	return nil
}

// backend is the native notification API of one OS.
type backend interface {
	// set replaces the watched directories with targets. It reports
	// whether a directory vanished before it could be watched.
	set(targets []*target) (missing bool, err error)
	// wait appends events to evs. It returns after events arrive, after
	// timeout (forever when negative), or after wake.
	wait(timeout time.Duration, evs []event) ([]event, error)
	// wake makes the current or next wait return. Safe for concurrent use.
	wake()
	// exact reports whether, once set returned, nothing created, removed or
	// renamed in a watched directory goes unreported: a missing directory
	// then needs no periodic look.
	exact() bool
	close() error
}

// target is one watched directory and the names that matter in it.
type target struct {
	dir string
	// names are files whose changes are reported.
	names []string
	// all reports every visible file (Dir mode).
	all bool
	// next is the missing child on the way to the wanted directory: its
	// creation means the watches must move down.
	next string
	// paths are dir joined with names and next, computed once.
	paths []string
	// moved lists watched child directories whose rename or removal must
	// move the watches: Windows does not report a watched directory's own
	// rename, and Linux reports its removal only once nobody has it open.
	// A target with nothing but a dir matters only for its own rename.
	moved []string
}

// stampPaths lists the full paths whose stamps matter.
func (t *target) stampPaths() []string {
	if t.paths == nil {
		for _, n := range t.names {
			t.paths = append(t.paths, filepath.Join(t.dir, n))
		}
		if t.next != "" {
			t.paths = append(t.paths, filepath.Join(t.dir, t.next))
		}
	}
	return t.paths
}

func (t *target) has(name string) bool {
	return slices.Contains(t.names, name) || t.all && visible(name)
}

// event is a change in a watched directory. An empty name means "something
// changed in dir" (kqueue, polling, overflow); an empty dir means anything
// may have changed, or a watch was lost.
type event struct {
	dir, name string
	// moved: the name was created, removed or renamed, so a link may now
	// point elsewhere. A plain write leaves links alone.
	moved bool
}

func visible(name string) bool {
	return name != "" && name[0] != '.' && name[len(name)-1] != '~'
}

type watcher struct {
	path    string
	dir     bool
	exact   bool // the backend's exact
	targets []*target
	chain   []string
	stamps  map[string]stamp
}

// chain lists the paths whose change can change what path names: path
// itself, every symlink met while resolving it, in the file name or in a
// parent directory (GNU stow links whole directories), and the final file.
// The resolved file is last.
func chain(path string) []string {
	path = filepath.Clean(path)
	out := []string{path}
	resolved, links := path, 0
	for {
		next, link, ok := resolveOnce(resolved)
		if !ok {
			break
		}
		if links++; links > 40 { // the kernel's symlink limit
			break
		}
		if !slices.Contains(out, link) {
			out = append(out, link)
		}
		if slices.Contains(out, next) && next != path {
			break // a loop: the file is unreadable anyway
		}
		resolved = next
	}
	if resolved != path {
		out = append(slices.DeleteFunc(out, func(p string) bool { return p == resolved }), resolved)
	}
	return out
}

// resolveOnce replaces the first symlink in path, from the root down, by its
// target. link is the symlink's own path.
func resolveOnce(path string) (next, link string, ok bool) {
	vol := filepath.VolumeName(path)
	rest := path[len(vol):]
	cur := vol
	for rest != "" {
		sep := strings.IndexByte(rest, filepath.Separator)
		var part string
		if sep < 0 {
			part, rest = rest, ""
		} else {
			part, rest = rest[:sep], rest[sep+1:]
		}
		if part == "" {
			cur += string(filepath.Separator)
			continue
		}
		cur = filepath.Join(cur, part)
		target, err := os.Readlink(cur)
		if err != nil {
			continue // not a link, or missing: later parts cannot resolve
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(cur), target)
		}
		return filepath.Join(target, rest), cur, true
	}
	return path, "", false
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// plan computes the targets for the current state of the file system.
func (w *watcher) plan() (targets []*target, files []string) {
	byDir := map[string]*target{}
	get := func(dir string) *target {
		t := byDir[dir]
		if t == nil {
			t = &target{dir: dir}
			byDir[dir] = t
			targets = append(targets, t)
		}
		return t
	}
	add := func(dir, name string, all bool) {
		if !isDir(dir) {
			// Watch the closest existing ancestor for the next missing child.
			child := dir
			for parent := filepath.Dir(child); ; parent = filepath.Dir(child) {
				if parent == child {
					return // nothing exists, not even the root
				}
				if isDir(parent) {
					get(parent).next = normName(filepath.Base(child))
					return
				}
				child = parent
			}
		}
		t := get(dir)
		t.all = t.all || all
		if name != "" && !slices.Contains(t.names, name) {
			t.names = append(t.names, name)
		}
	}
	if w.dir {
		files = []string{w.path}
		add(w.path, "", true)
		if w.exact && !isDir(w.path) {
			// A dangling link: wait for its target, or for another link.
			files = chain(w.path)
			for _, f := range files[:len(files)-1] {
				if _, err := os.Readlink(f); err == nil {
					add(filepath.Dir(f), filepath.Base(f), false)
				}
			}
			add(files[len(files)-1], "", true)
		}
	} else {
		files = chain(w.path)
		for _, f := range files {
			add(filepath.Dir(f), normName(filepath.Base(f)), false)
		}
	}
	if runtime.GOOS == "windows" {
		for _, t := range slices.Clone(targets) {
			if parent := filepath.Dir(t.dir); parent != t.dir && isDir(parent) {
				p := get(parent)
				p.moved = append(p.moved, normName(filepath.Base(t.dir)))
			}
		}
	}
	if w.exact && waiting(targets) {
		// The missing directory may also appear because an ancestor of a
		// watched one is replaced, which says nothing in the latter: watch
		// them all, up to the root. An ancestor is only removed once empty,
		// so only the removal of the watched directory itself matters.
		for _, t := range slices.Clone(targets) {
			child := t.dir
			for parent := filepath.Dir(child); parent != child; parent = filepath.Dir(child) {
				p := get(parent)
				if child == t.dir {
					p.moved = append(p.moved, filepath.Base(child))
				}
				child = parent
			}
		}
	}
	return targets, files
}

// waiting reports whether a wanted directory is missing.
func waiting(targets []*target) bool {
	return slices.ContainsFunc(targets, func(t *target) bool { return t.next != "" })
}

// hidden reports whether a missing directory could appear without an event
// in targets.
func hidden(targets []*target, files []string) bool {
	if !waiting(targets) {
		return false
	}
	for _, t := range targets {
		if t.next == "" {
			continue
		}
		// It may exist already, in a directory that cannot be searched.
		if _, err := os.Lstat(filepath.Join(t.dir, t.next)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return true
		}
	}
	for _, f := range files {
		// chain resolves "link/../name" by its text, the system does not.
		if link, err := os.Readlink(f); err == nil && climbs(link) {
			return true
		}
	}
	return false
}

// climbs reports whether path has a ".." after a name.
func climbs(path string) bool {
	named := false
	for part := range strings.SplitSeq(path, string(filepath.Separator)) {
		switch part {
		case "", ".":
		case "..":
			if named {
				return true
			}
		default:
			named = true
		}
	}
	return false
}

// rewatchChanged installs the watches again. It reports whether to look
// again later, because a creation may go unseen, and whether the watched
// files changed meanwhile: a link was retargeted, a missing directory
// appeared, or a file changed while it was not watched.
func (w *watcher) rewatchChanged(b backend) (again, changed bool, err error) {
	targets, files := w.plan()
	waited := waiting(w.targets)
	for i := 1; ; i++ {
		if again, err = b.set(targets); err != nil {
			return again, false, err
		}
		if !w.exact {
			again = again || waiting(targets)
			break
		}
		// What changed before the watches were installed sent no event: they
		// are right only if the same plan still holds.
		newTargets, newFiles := w.plan()
		if slices.Equal(files, newFiles) && sameTargets(targets, newTargets) {
			again = again || hidden(targets, files)
			break
		}
		if i == maxInstalls {
			again = true
			break
		}
		waited = waited || waiting(targets)
		targets, files = newTargets, newFiles
	}
	if w.exact && waited && !waiting(targets) {
		// The ancestors are not watched any more, but whoever creates the
		// directory may still be moving them: look once more.
		again = true
	}
	changed = w.chain != nil && !slices.Equal(files, w.chain) || !sameTargets(targets, w.targets)
	w.targets, w.chain = targets, files
	old := w.stamps
	w.stamps = make(map[string]stamp, len(old))
	for _, t := range targets {
		w.stampsChanged(t)
	}
	changed = changed || !maps.Equal(old, w.stamps)
	return again, changed, nil
}

func sameTargets(a, b []*target) bool {
	return slices.EqualFunc(a, b, func(x, y *target) bool {
		return x.dir == y.dir && x.all == y.all && x.next == y.next && slices.Equal(x.names, y.names) &&
			slices.Equal(x.moved, y.moved)
	})
}

// classify reports whether evs touch a watched file, whether the watches
// must be installed again, and whether to look again later because a
// watch was lost.
func (w *watcher) classify(evs []event) (relevant, rewatch, recheck bool) {
	relinked := false
	for _, ev := range evs {
		if ev.dir == "" {
			relevant, rewatch, recheck = true, true, true
			continue
		}
		t := w.find(ev.dir)
		if t == nil {
			continue
		}
		if ev.name == "" {
			if w.stampsChanged(t) {
				// kqueue watches files by descriptor: a replaced file needs a new one.
				relevant, rewatch = true, true
			}
			continue
		}
		name := normName(ev.name)
		if t.next != "" && name == t.next || ev.moved && slices.Contains(t.moved, name) {
			relevant, rewatch = true, true
		}
		if ev.moved && !rewatch && !isDir(t.dir) {
			// Some systems (Windows, network file systems) do not report a
			// watched directory that was removed: look again later.
			relevant, rewatch, recheck = true, true, true
			continue
		}
		if t.has(name) {
			if t.all && ev.moved && isDir(filepath.Join(t.dir, name)) {
				continue // Dir mode ignores subdirectories
			}
			relevant = true
			relinked = relinked || ev.moved
			// Windows reports a removed directory only once its last handle,
			// ours, closes: after a removal inside it, look again later. The
			// stamps keep that second look from reporting the change twice.
			recheck = recheck || ev.moved && runtime.GOOS == "windows"
		}
	}
	// In Dir mode a longer chain is a dangling link's.
	if relinked && !rewatch && (!w.dir || len(w.chain) > 1) && !slices.Equal(chain(w.path), w.chain) {
		rewatch = true // a link points elsewhere now
	}
	return relevant, rewatch, recheck
}

func (w *watcher) find(dir string) *target {
	for _, t := range w.targets {
		if t.dir == dir {
			return t
		}
	}
	return nil
}

// stamp identifies a version of a file without reading it.
type stamp struct {
	size  int64
	mtime int64
	mode  fs.FileMode
	id    uint64
}

func stampOf(info fs.FileInfo) stamp {
	return stamp{size: info.Size(), mtime: info.ModTime().UnixNano(), mode: info.Mode(), id: fileID(info)}
}

// stampsChanged refreshes the stamps of the files that matter in t and
// reports whether any was created, changed or removed.
func (w *watcher) stampsChanged(t *target) bool {
	changed := false
	check := func(key string, info fs.FileInfo) {
		old, had := w.stamps[key]
		if info == nil {
			if had {
				delete(w.stamps, key)
				changed = true
			}
			return
		}
		if s := stampOf(info); !had || old != s {
			w.stamps[key] = s
			changed = true
		}
	}
	paths := t.stampPaths()
	for _, p := range paths {
		info, err := os.Lstat(p)
		if err != nil {
			info = nil
		}
		check(p, info)
	}
	if t.all {
		entries, _ := os.ReadDir(t.dir)
		live := map[string]bool{}
		for _, e := range entries {
			if !visible(e.Name()) || e.IsDir() {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			key := filepath.Join(t.dir, e.Name())
			live[key] = true
			check(key, info)
		}
		for key := range w.stamps {
			if filepath.Dir(key) == t.dir && !live[key] && !slices.Contains(paths, key) {
				delete(w.stamps, key)
				changed = true
			}
		}
	}
	return changed
}

// normName folds the case of names on Windows, whose file names ignore it.
func normName(name string) string {
	if runtime.GOOS == "windows" {
		return strings.ToLower(name)
	}
	return name
}
