package main

import "golang.org/x/sys/unix"

// renameNoReplace renames from to to, failing with EEXIST when to is there (RENAME_NOREPLACE),
// never replacing it, a directory included.
func renameNoReplace(from, to string) error {
	return unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_NOREPLACE)
}
