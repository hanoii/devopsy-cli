package main

import "golang.org/x/sys/unix"

// renameNoReplace renames from to to, failing with EEXIST when to is there (RENAME_EXCL),
// never replacing it, a directory included.
func renameNoReplace(from, to string) error {
	return unix.RenamexNp(from, to, unix.RENAME_EXCL)
}
