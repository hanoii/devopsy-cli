package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/klauspost/compress/zstd"
)

// A tar from elsewhere (an import's, an imported snapshot's data) is read once, by
// archive/tar, which both checks it (readTar) and writes it again (tarWriter), and GNU tar
// extracts only what devopsy wrote: two parsers read one tar differently (a GNU.sparse.size
// record alone, a long name beside a pax path, a ustar prefix in a GNU header), and every
// member the checks never saw would land. What is written is each member as checked, its
// name, type, link, mode, owners, time and data, and nothing else of the headers.

// tarWriter writes the members readTar accepts to w, in order: through archive/tar's writer,
// a sparse member by hand (writeSparse), which that writer does not write, its data buffered in
// a file of its own (tmp, os.CreateTemp's pattern there, swept as the caller sweeps its own)
// with its holes, so the copy keeps them as GNU tar's take made them.
type tarWriter struct {
	w             io.Writer
	tw            *tar.Writer
	tmpDir, tmpAs string
}

func newTarWriter(w io.Writer, tmpDir, tmpAs string) *tarWriter {
	return &tarWriter{w: w, tw: tar.NewWriter(w), tmpDir: tmpDir, tmpAs: tmpAs}
}

// global writes an export's record (images.ExportKey) as the first header, a pax global one,
// as exportHeader does: nothing else of a global header, which GNU tar applies to every member.
func (t *tarWriter) global(h *tar.Header) error {
	v, ok := h.PAXRecords[images.ExportKey]
	if !ok {
		return nil
	}
	return t.tw.WriteHeader(&tar.Header{Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{images.ExportKey: v}})
}

// member writes h, a member readTar accepted, its data from r.
func (t *tarWriter) member(h *tar.Header, r io.Reader) error {
	nh := &tar.Header{Typeflag: h.Typeflag, Name: h.Name, Mode: h.Mode, Uid: h.Uid, Gid: h.Gid, ModTime: h.ModTime, Format: tar.FormatPAX}
	switch h.Typeflag {
	case tar.TypeSymlink, tar.TypeLink:
		nh.Linkname = h.Linkname
	case tar.TypeDir:
	default:
		if sparse(h) {
			return t.writeSparse(nh, h.Size, r)
		}
		nh.Typeflag, nh.Size = tar.TypeReg, h.Size
	}
	if err := t.tw.WriteHeader(nh); err != nil {
		return err
	}
	if nh.Size == 0 {
		return nil
	}
	_, err := io.Copy(t.tw, r)
	return err
}

// close ends the tar: its end-of-archive blocks.
func (t *tarWriter) close() error { return t.tw.Close() }

// sparse says whether h is a sparse file, as GNU tar writes one (--sparse, a take's): its old
// format's type or its pax records.
func sparse(h *tar.Header) bool {
	if h.Typeflag == tar.TypeGNUSparse {
		return true
	}
	for k := range h.PAXRecords {
		if strings.HasPrefix(k, "GNU.sparse.") {
			return true
		}
	}
	return false
}

// span is a stretch of a sparse file's data; what lies between spans is holes.
type span struct{ off, n int64 }

// writeSparse writes h, of size bytes read from r with its holes as zeros, as GNU tar's pax
// sparse format 1.0 has it: a pax header naming the file and its size, then a member whose data
// is the map of its spans, padded to a block, and the spans' bytes. A hole is every block of
// 512 zeros, as GNU tar finds them where the filesystem says none. The data waits in a file
// of its own, with the same holes, since the map comes before it.
func (t *tarWriter) writeSparse(h *tar.Header, size int64, r io.Reader) error {
	f, err := os.CreateTemp(t.tmpDir, t.tmpAs)
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	var spans []span
	block := make([]byte, blockSize)
	for off := int64(0); off < size; {
		n, err := io.ReadFull(r, block[:min(blockSize, size-off)])
		if err != nil {
			return err
		}
		if !allZero(block[:n]) {
			if _, err := f.WriteAt(block[:n], off); err != nil {
				return err
			}
			if l := len(spans) - 1; l >= 0 && spans[l].off+spans[l].n == off {
				spans[l].n += int64(n)
			} else {
				spans = append(spans, span{off, int64(n)})
			}
		}
		off += int64(n)
	}
	// A file ending in a hole ends its map with a span of none at its size, as GNU tar's.
	if l := len(spans) - 1; l < 0 || spans[l].off+spans[l].n < size {
		spans = append(spans, span{size, 0})
	}
	var m bytes.Buffer
	fmt.Fprintf(&m, "%d\n", len(spans))
	data := int64(0)
	for _, s := range spans {
		fmt.Fprintf(&m, "%d\n%d\n", s.off, s.n)
		data += s.n
	}
	m.Write(make([]byte, pad(int64(m.Len()))))
	stored := int64(m.Len()) + data
	records := paxRecord("GNU.sparse.major", "1") + paxRecord("GNU.sparse.minor", "0") +
		paxRecord("GNU.sparse.name", h.Name) + paxRecord("GNU.sparse.realsize", strconv.FormatInt(size, 10)) +
		paxRecord("size", strconv.FormatInt(stored, 10)) + paxRecord("uid", strconv.Itoa(h.Uid)) +
		paxRecord("gid", strconv.Itoa(h.Gid)) + paxRecord("mtime", strconv.FormatInt(h.ModTime.Unix(), 10))
	// archive/tar's writer pads what it wrote last; past that, the blocks are this one's.
	if err := t.tw.Flush(); err != nil {
		return err
	}
	base := path.Base(h.Name)
	var b bytes.Buffer
	b.Write(ustarHeader("./PaxHeaders/"+base, 0o644, 0, 0, int64(len(records)), 0, tar.TypeXHeader))
	b.WriteString(records)
	b.Write(make([]byte, pad(int64(len(records)))))
	b.Write(ustarHeader("./GNUSparseFile.0/"+base, h.Mode, 0, 0, 0, 0, tar.TypeReg))
	b.Write(m.Bytes())
	if _, err := t.w.Write(b.Bytes()); err != nil {
		return err
	}
	for _, s := range spans {
		if _, err := io.Copy(t.w, io.NewSectionReader(f, s.off, s.n)); err != nil {
			return err
		}
	}
	_, err = t.w.Write(make([]byte, pad(data)))
	return err
}

// blockSize is a tar's block.
const blockSize = 512

// pad is what n bytes need to end on a block.
func pad(n int64) int64 { return (blockSize - n%blockSize) % blockSize }

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// paxRecord is one pax extended header record, "<length> <key>=<value>\n", its length counting
// itself.
func paxRecord(k, v string) string {
	s := " " + k + "=" + v + "\n"
	for n := len(s) + 1; ; n++ {
		if r := strconv.Itoa(n) + s; len(r) == n {
			return r
		}
	}
}

// ustarHeader is a ustar header block of these fields, its name cut to the field (a pax record
// says the real one), a number too large for its field written as 0 (the same).
func ustarHeader(name string, mode int64, uid, gid int, size, mtime int64, typeflag byte) []byte {
	h := make([]byte, blockSize)
	copy(h[0:100], name[:min(len(name), 100)])
	octal := func(field []byte, v int64) {
		digits := len(field) - 1
		s := strconv.FormatInt(v, 8)
		if v < 0 || len(s) > digits {
			s = "0"
		}
		copy(field, strings.Repeat("0", digits-len(s))+s)
	}
	octal(h[100:108], mode&0o7777)
	octal(h[108:116], int64(uid))
	octal(h[116:124], int64(gid))
	octal(h[124:136], size)
	octal(h[136:148], mtime)
	h[156] = typeflag
	copy(h[257:263], "ustar\x00")
	copy(h[263:265], "00")
	copy(h[148:156], "        ")
	sum := 0
	for _, c := range h {
		sum += int(c)
	}
	copy(h[148:156], fmt.Sprintf("%06o\x00 ", sum))
	return h
}

// canonSpool checks the tar in spool (readTar) and puts in its place the tar devopsy wrote of
// what it checked, which the extraction reads: written beside it under its own name and a
// suffix, which a leftover's sweep (removeSpools) takes too.
func canonSpool(spool string) ([]tarEntry, error) {
	in, err := os.Open(spool)
	if err != nil {
		return nil, err
	}
	defer in.Close()
	dir, name := filepath.Split(spool)
	out, err := os.CreateTemp(dir, name+".")
	if err != nil {
		return nil, err
	}
	defer os.Remove(out.Name())
	bw := bufio.NewWriterSize(out, 1<<20)
	entries, err := readTar(in, newTarWriter(bw, dir, name+".sparse."))
	if err == nil {
		err = bw.Flush()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	return entries, os.Rename(out.Name(), spool)
}

// copyTar checks the tar r streams (readTar), file's decompressed, and writes what it checked
// to a file beside file, a snapshot's data tar, compressed as file is (zstd, a take's), which
// done(true) puts in file's place and done(false) removes: the caller calls it once, when the
// whole tar and its own checks passed or not.
func copyTar(r io.Reader, file string) (entries []tarEntry, done func(keep bool) error, err error) {
	dir, name := filepath.Split(file)
	out, err := os.CreateTemp(dir, "."+name+".")
	if err != nil {
		return nil, nil, err
	}
	done = func(keep bool) error {
		defer os.Remove(out.Name())
		if !keep {
			out.Close()
			return nil
		}
		if err := out.Close(); err != nil {
			return err
		}
		return os.Rename(out.Name(), file)
	}
	var w io.WriteCloser = nopCloser{out}
	if zstdFile(file) {
		if w, err = zstd.NewWriter(out); err != nil {
			return nil, done, err
		}
	}
	bw := bufio.NewWriterSize(w, 1<<20)
	entries, err = readTar(r, newTarWriter(bw, dir, "."+name+".sparse."))
	if err == nil {
		err = bw.Flush()
	}
	if cerr := w.Close(); err == nil {
		err = cerr
	}
	return entries, done, err
}

// zstdFile says whether file starts as a zstd frame does.
func zstdFile(file string) bool {
	f, err := os.Open(file)
	if err != nil {
		return false
	}
	defer f.Close()
	magic := make([]byte, 4)
	_, err = io.ReadFull(f, magic)
	return err == nil && bytes.Equal(magic, []byte{0x28, 0xb5, 0x2f, 0xfd})
}

type nopCloser struct{ io.Writer }

func (nopCloser) Close() error { return nil }
