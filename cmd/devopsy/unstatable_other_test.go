//go:build !darwin

package main

import (
	"os"
	"testing"
)

// unstatableFile is none here: Linux's /dev/fd gives every entry its type, so a listing
// never stats one.
func unstatableFile(*testing.T) *os.File { return nil }
