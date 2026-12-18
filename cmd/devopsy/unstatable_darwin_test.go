package main

import (
	"fmt"
	"os"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

// unstatableFile is a descriptor /dev/fd lists and a stat of /dev/fd/<n> refuses (EBADF):
// POSIX shared memory, unlinked at once.
func unstatableFile(t *testing.T) *os.File {
	name, err := syscall.BytePtrFromString(fmt.Sprintf("/devopsy-test-%d", os.Getpid()))
	if err != nil {
		t.Fatal(err)
	}
	fd, _, errno := syscall.Syscall(unix.SYS_SHM_OPEN, uintptr(unsafe.Pointer(name)), uintptr(os.O_CREATE|os.O_RDWR), 0o600)
	if errno != 0 {
		t.Fatal(errno)
	}
	syscall.Syscall(unix.SYS_SHM_UNLINK, uintptr(unsafe.Pointer(name)), 0, 0)
	return os.NewFile(fd, "shm")
}
