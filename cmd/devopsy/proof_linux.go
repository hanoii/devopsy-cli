package main

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// memProof is token in a memory file (memfd_create), no file system's, so a full disk or a temp
// directory that is gone takes nothing from it: made without close-on-exec, its descriptor is
// left open across an exec for the project's file to inherit, as tempProof's.
func memProof(token string) (*os.File, error) {
	fd, err := unix.MemfdCreate("devopsy-proof", 0)
	if err != nil {
		return nil, fmt.Errorf("memfd_create: %w", err)
	}
	// Named as the kernel names it (/proc/self/fd), so a write that fails says what it wrote to.
	f := os.NewFile(uintptr(fd), "memfd:devopsy-proof")
	if _, err := f.WriteString(token); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
