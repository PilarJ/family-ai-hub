package main

import (
	"errors"
	"io/fs"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

const watchMask = syscall.IN_MOVED_TO | syscall.IN_CLOSE_WRITE | syscall.IN_DELETE

// watcher counts every write and removal under a directory with inotify, so a
// second write of identical content is counted like any other.
type watcher struct {
	fd   int
	dirs map[int32]string
}

func newWatcher(root string) (*watcher, error) {
	fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
	if err != nil {
		return nil, err
	}
	w := &watcher{fd: fd, dirs: map[int32]string{}}
	return w, filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		wd, err := syscall.InotifyAddWatch(fd, p, watchMask)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		w.dirs[int32(wd)] = filepath.ToSlash(rel)
		return err
	})
}

// drain adds the writes seen since the last call. Temporary files of an atomic
// write start with a dot and are not counted; the rename onto the target is.
func (w *watcher) drain(into map[string]int) error {
	buf := make([]byte, 64<<10)
	for {
		n, err := syscall.Read(w.fd, buf)
		if errors.Is(err, syscall.EAGAIN) {
			return nil
		}
		if err != nil {
			return err
		}
		for at := 0; at+syscall.SizeofInotifyEvent <= n; {
			e := (*syscall.InotifyEvent)(unsafe.Pointer(&buf[at]))
			if e.Mask&syscall.IN_Q_OVERFLOW != 0 {
				return errors.New("the inotify queue overflowed, the write count is incomplete")
			}
			start := at + syscall.SizeofInotifyEvent
			at = start + int(e.Len)
			name := strings.TrimRight(string(buf[start:at]), "\x00")
			if name != "" && !strings.HasPrefix(name, ".") {
				into[path.Join(w.dirs[e.Wd], name)]++
			}
		}
	}
}
