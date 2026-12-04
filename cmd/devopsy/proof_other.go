//go:build !linux

package main

import "os"

// memProof is no carrier off Linux, which has no memory file: tempProof holds the token there.
func memProof(string) (*os.File, error) { return nil, nil }
