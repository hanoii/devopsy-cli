package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/klauspost/compress/zstd"
	"golang.org/x/sys/unix"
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
// with its holes, so the copy keeps them as GNU tar's take made them. What fails in writing the
// copy (a write, its files) is a copyFailure, never the tar's.
type tarWriter struct {
	w             io.Writer
	tw            *tar.Writer
	tmpDir, tmpAs string
	ctx           context.Context
}

func newTarWriter(ctx context.Context, w io.Writer, tmpDir, tmpAs string) *tarWriter {
	w = failWriter{w}
	return &tarWriter{w: w, tw: tar.NewWriter(w), tmpDir: tmpDir, tmpAs: tmpAs, ctx: ctx}
}

// copyFailure is what failed in writing a tar's copy (a disk full, its file), not in the tar.
type copyFailure struct{ err error }

func (c copyFailure) Error() string { return "the tar's copy: " + c.err.Error() }
func (c copyFailure) Unwrap() error { return c.err }

// copyFailed is err as a copyFailure, nil for none, one already as it is.
func copyFailed(err error) error {
	var c copyFailure
	if err == nil || errors.As(err, &c) {
		return err
	}
	return copyFailure{err}
}

// failWriter is w, its write errors copyFailures.
type failWriter struct{ w io.Writer }

func (f failWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	return n, copyFailed(err)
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
	_, err := io.Copy(t.tw, ctxReader{t.ctx, r})
	return err
}

// close ends the tar: its end-of-archive blocks.
func (t *tarWriter) close() error { return t.tw.Close() }

// ctxReader is r until ctx is done (an interrupt), its reads failing then.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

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

// free is the bytes free where the copy is written (tmpDir), which bounds a sparse member's real
// size beside maxSparseSize: its holes are read back as zeros, a cost of its size, and one
// larger than the disk holds lands on no disk here. All of int64 when it cannot be read.
func (t *tarWriter) free() int64 {
	var st unix.Statfs_t
	if unix.Statfs(t.tmpDir, &st) != nil {
		return math.MaxInt64
	}
	return int64(st.Bavail) * int64(st.Bsize)
}

// span is a stretch of a sparse file's data; what lies between spans is holes.
type span struct{ off, n int64 }

// maxSparseSize is the largest real size of a sparse member the copy takes: a petabyte, more
// than any server's disk holds, its holes alone read back as zeros for long minutes.
const maxSparseSize = 1 << 50

// maxSpans bounds a sparse member's map: past it, the rest of the file is data, zeros included,
// so a file of a million holes costs no more memory than one of fewer.
const maxSpans = 1 << 20

// sparseChunk is how much of a sparse member is read at once: a chunk of zeros is a hole whole,
// and only one holding data is cut into blocks.
const sparseChunk = 1 << 20

// writeSparse writes h, of size bytes read from r with its holes as zeros, as GNU tar's pax
// sparse format 1.0 has it: a pax header naming the file and its size, then a member whose data
// is the map of its spans, padded to a block, and the spans' bytes. A hole is every block of
// 512 zeros, as GNU tar finds them where the filesystem says none, read a chunk at a time. The
// data waits in a file of its own, with the same holes, since the map comes before it. Its
// header is one archive/tar's writer takes (a name with no NUL, a file's with no trailing
// slash): what that writer refuses, GNU tar reads otherwise than archive/tar did.
func (t *tarWriter) writeSparse(h *tar.Header, size int64, r io.Reader) error {
	if size > maxSparseSize || size > t.free() {
		return fmt.Errorf("%w: %s is a sparse file of %d bytes, more than the disk it lands on holds", errMember, h.Name, size)
	}
	if err := tar.NewWriter(io.Discard).WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: h.Name, Mode: h.Mode, Uid: h.Uid, Gid: h.Gid, ModTime: h.ModTime, Size: size, Format: tar.FormatPAX}); err != nil {
		return fmt.Errorf("%w: %s: %v", errMember, h.Name, err)
	}
	f, err := os.CreateTemp(t.tmpDir, t.tmpAs)
	if err != nil {
		return copyFailed(err)
	}
	defer os.Remove(f.Name())
	defer f.Close()
	var spans []span
	add := func(off int64, n int) {
		if l := len(spans) - 1; l >= 0 && (spans[l].off+spans[l].n == off || len(spans) >= maxSpans) {
			spans[l].n = off + int64(n) - spans[l].off
			return
		}
		spans = append(spans, span{off, int64(n)})
	}
	chunk, zero := make([]byte, sparseChunk), make([]byte, sparseChunk)
	for off := int64(0); off < size; {
		if err := t.ctx.Err(); err != nil {
			return err
		}
		n, err := io.ReadFull(r, chunk[:min(sparseChunk, size-off)])
		if err != nil {
			return err
		}
		if !bytes.Equal(chunk[:n], zero[:n]) {
			for i := 0; i < n; i += blockSize {
				b := chunk[i:min(i+blockSize, n)]
				if len(spans) < maxSpans && bytes.Equal(b, zero[:len(b)]) {
					continue
				}
				if _, err := f.WriteAt(b, off+int64(i)); err != nil {
					return copyFailed(err)
				}
				add(off+int64(i), len(b))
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
			return copyFailed(err)
		}
	}
	_, err = t.w.Write(make([]byte, pad(data)))
	return err
}

// blockSize is a tar's block.
const blockSize = 512

// pad is what n bytes need to end on a block.
func pad(n int64) int64 { return (blockSize - n%blockSize) % blockSize }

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
// suffix, which a leftover's sweep (removeSpools) takes too. What fails in writing the copy is
// a copyFailure.
func canonSpool(ctx context.Context, spool string) ([]tarEntry, error) {
	in, err := os.Open(spool)
	if err != nil {
		return nil, err
	}
	defer in.Close()
	dir, name := filepath.Split(spool)
	out, err := os.CreateTemp(dir, name+".")
	if err != nil {
		return nil, copyFailed(err)
	}
	defer os.Remove(out.Name())
	bw := bufio.NewWriterSize(failWriter{out}, 1<<20)
	entries, err := readTar(ctx, in, newTarWriter(ctx, bw, dir, name+".sparse."))
	if err == nil {
		err = bw.Flush()
	}
	if cerr := out.Close(); err == nil {
		err = copyFailed(cerr)
	}
	if err != nil {
		return nil, err
	}
	return entries, copyFailed(os.Rename(out.Name(), spool))
}

// copyTar checks the tar r streams (readTar), file's decompressed, and writes what it checked
// to a file beside file, a snapshot's data tar, compressed as a take's are (zstd), which
// done(true) puts in file's place and done(false) removes: the caller calls it once, when the
// whole tar and its own checks passed or not. What fails in writing the copy is a copyFailure.
func copyTar(ctx context.Context, r io.Reader, file string) (entries []tarEntry, done func(keep bool) error, err error) {
	dir, name := filepath.Split(file)
	out, err := os.CreateTemp(dir, "."+name+".")
	if err != nil {
		return nil, nil, copyFailed(err)
	}
	done = func(keep bool) error {
		defer os.Remove(out.Name())
		if !keep {
			out.Close()
			return nil
		}
		if err := out.Close(); err != nil {
			return copyFailed(err)
		}
		return copyFailed(os.Rename(out.Name(), file))
	}
	zw, err := zstd.NewWriter(failWriter{out})
	if err != nil {
		return nil, done, copyFailed(err)
	}
	bw := bufio.NewWriterSize(zw, 1<<20)
	entries, err = readTar(ctx, r, newTarWriter(ctx, bw, dir, "."+name+".sparse."))
	if err == nil {
		err = copyFailed(bw.Flush())
	}
	if cerr := zw.Close(); err == nil {
		err = copyFailed(cerr)
	}
	return entries, done, err
}
