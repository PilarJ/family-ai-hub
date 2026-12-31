// Package safefile reads files that another, less trusted process can replace.
package safefile

import (
	"fmt"
	"os"
	"syscall"
)

// Open opens a plain file for reading. It never blocks: a pipe or a directory
// planted at the name is an error, not a wait.
func Open(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err == nil && !st.Mode().IsRegular() {
		err = fmt.Errorf("%s: not a plain file", path)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}
