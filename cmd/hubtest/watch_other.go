//go:build !linux

package main

import "errors"

// watcher needs inotify; the fake Home Assistant only runs in a container.
type watcher struct{}

func newWatcher(string) (*watcher, error) {
	return nil, errors.New("counting writes requires Linux")
}

func (w *watcher) drain(map[string]int) error { return nil }
