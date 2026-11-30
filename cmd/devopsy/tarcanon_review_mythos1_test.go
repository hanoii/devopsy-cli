package main

import (
	"archive/tar"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// reviewCopy runs canonSpool over data and returns the copy's members as archive/tar reads
// them, and as GNU tar lists them where there is one (nil otherwise); refused says the whole
// tar was refused, which extracts nothing.
func reviewCopy(t *testing.T, data []byte) (checked []*tar.Header, gnu []string, refused bool) {
	t.Helper()
	spool := filepath.Join(t.TempDir(), "spool")
	write(t, spool, string(data), 0o600)
	if _, err := canonSpool(spool); err != nil {
		return nil, nil, true
	}
	b, err := os.ReadFile(spool)
	if err != nil {
		t.Fatal(err)
	}
	for tr := tar.NewReader(bytes.NewReader(b)); ; {
		h, err := tr.Next()
		if err != nil {
			break
		}
		if h.Typeflag != tar.TypeXGlobalHeader {
			checked = append(checked, h)
		}
	}
	if out, err := exec.Command("tar", "--version").Output(); err == nil && strings.Contains(string(out), "GNU tar") {
		out, err := exec.Command("tar", "-tf", spool).CombinedOutput()
		if err != nil {
			t.Fatalf("GNU tar's listing of the copy: %v\n%s", err, out)
		}
		gnu = strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	}
	return checked, gnu, false
}

// A regular file whose name ends with a slash is refused whole, by archive/tar's writer,
// which the copy leans on: archive/tar reads it as a file (only the old type '\0' becomes a
// directory there), and GNU tar 1.35 takes a regular member with a trailing slash for a
// directory (BSD's convention, extract.c) and does not skip its data, so it reads the file's
// bytes as headers: members the checks never saw. Run by hand on the raw tar in debian:trixie
// with the extraction's own flags: storage/sda (a block device) and storage/public -> / landed,
// tar exiting 0. A copy that wrote the name as it came (a writer of devopsy's own, as the
// sparse one is) would bring the smuggling back.
func TestReviewCopyRegularFileNamedAsDirectory(t *testing.T) {
	t.Parallel()
	const ustar = "ustar\x0000"
	inner := bytes.Join([][]byte{
		rawHeader("storage/sda", '4', 0, "", 0o666, ustar, "", 8),
		rawHeader("storage/public", '2', 0, "/", 0o777, ustar, "", -1),
	}, nil)
	data := bytes.Join([][]byte{
		rawHeader("storage/", '5', 0, "", 0o755, ustar, "", -1),
		rawHeader("storage/d/", '0', len(inner), "", 0o644, ustar, "", -1), inner,
		rawHeader("storage/after", '0', 0, "", 0o644, ustar, "", -1),
		make([]byte, 1024),
	}, nil)
	checked, gnu, refused := reviewCopy(t, data)
	if refused {
		return
	}
	var names []string
	for _, h := range checked {
		names = append(names, h.Name)
		if h.Typeflag != tar.TypeDir && strings.HasSuffix(h.Name, "/") {
			t.Errorf("the copy holds %q as a file (type %q): GNU tar makes a directory of it and reads its %d bytes as headers", h.Name, h.Typeflag, h.Size)
		}
	}
	if gnu != nil && !slices.Equal(gnu, names) {
		t.Errorf("GNU tar reads %q of the copy, the checks %q", gnu, names)
	}
}

// Review (mythos1, round 1), a bug while it fails: a sparse member's name with a NUL.
// archive/tar refuses a NUL in a pax path, but takes one in GNU.sparse.name, a sparse file's
// name; its own writer would refuse to write it, and writeSparse, which writes that record by
// hand, does not. GNU tar reads the name as a C string, to the NUL: the file lands under
// another name than the one checked (storage/public here, where the checks saw
// "storage/public\x00x": a file a label excludes, or one written through a link of that
// name, since the extraction runs with --overwrite). Run by hand in debian:trixie on the copy:
// storage/public landed.
func TestReviewCopySparseNameWithNUL(t *testing.T) {
	t.Parallel()
	const ustar = "ustar\x0000"
	padded := func(b []byte) []byte { return append(b, make([]byte, (512-len(b)%512)%512)...) }
	records := paxRecord("GNU.sparse.major", "1") + paxRecord("GNU.sparse.minor", "0") +
		paxRecord("GNU.sparse.name", "storage/public\x00x") + paxRecord("GNU.sparse.realsize", "5")
	stored := append(padded([]byte("1\n0\n5\n")), "hello"...)
	data := bytes.Join([][]byte{
		rawHeader("storage/", '5', 0, "", 0o755, ustar, "", -1),
		rawHeader("PaxHeaders/x", 'x', len(records), "", 0o644, ustar, "", -1), padded([]byte(records)),
		rawHeader("GNUSparseFile.0/x", '0', len(stored), "", 0o644, ustar, "", -1), padded(stored),
		make([]byte, 1024),
	}, nil)
	checked, gnu, refused := reviewCopy(t, data)
	if refused {
		return
	}
	var names []string
	for _, h := range checked {
		names = append(names, h.Name)
		if strings.ContainsRune(h.Name, 0) {
			t.Errorf("the copy holds the name %q: GNU tar reads it to its NUL", h.Name)
		}
	}
	if gnu != nil && !slices.Equal(gnu, names) {
		t.Errorf("GNU tar reads %q of the copy, the checks %q", gnu, names)
	}
}

// Review (mythos1, round 1), a bug while it fails: a sparse file that is nearly all hole. A
// take's tar holds it in a few blocks, and the checks used to skip it; the copy reads its
// whole size back from archive/tar as zeros, 512 bytes a call, to find the holes again: 64 GiB
// of hole here (a 2 kB tar), which GNU tar extracts at once, and a size a crafted tar may set
// to anything (8 EiB never ends). The bound is this test's own, generous for a tar of 2 kB.
func TestReviewCopySparseHoleCost(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("reads 64 GiB of zeros while the bug is there")
	}
	const ustar = "ustar\x0000"
	padded := func(b []byte) []byte { return append(b, make([]byte, (512-len(b)%512)%512)...) }
	const size = "68719476736" // 64 GiB
	records := paxRecord("GNU.sparse.major", "1") + paxRecord("GNU.sparse.minor", "0") +
		paxRecord("GNU.sparse.name", "storage/disk.img") + paxRecord("GNU.sparse.realsize", size)
	stored := padded([]byte("1\n" + size + "\n0\n"))
	data := bytes.Join([][]byte{
		rawHeader("storage/", '5', 0, "", 0o755, ustar, "", -1),
		rawHeader("PaxHeaders/x", 'x', len(records), "", 0o644, ustar, "", -1), padded([]byte(records)),
		rawHeader("GNUSparseFile.0/disk.img", '0', len(stored), "", 0o644, ustar, "", -1), stored,
		make([]byte, 1024),
	}, nil)
	spool := filepath.Join(t.TempDir(), "spool")
	write(t, spool, string(data), 0o600)
	done := make(chan error, 1)
	go func() { _, err := canonSpool(spool); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the copy: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Errorf("the copy of a 2 kB tar holding one 64 GiB hole still runs after 10 s")
	}
}
