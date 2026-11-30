package main

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/images"
)

// The checks of a tar of data before anything changes (tarEntriesIn): every member a plain path
// of an entry, every link inside it, the archive whole. Import, restore and a snapshot's import
// share them.

// errNoTarEnd is a tar without its end-of-archive blocks: cut short,
// maybe right after a member.
var errNoTarEnd = errors.New("no end-of-archive blocks: cut short?")

// tarEntry is a top-level entry of mnt an import's tar carries: its
// name, the names the archive gives it (storage, ./storage), which its
// extraction selects its members by (GNU tar matches ./storage/x only
// by ./storage), and whether it is a file.
type tarEntry struct {
	name  string
	forms []string
	file  bool
	// volume is the named volume the entry is, by the service's labels
	// (its key is name): extracted into it, never into mnt.
	volume *cli.Volume
	// links are its symbolic links' names, clean (storage/public), and
	// tar the tar's links, for a walk through them (linkAtBind).
	links []string
	tar   *tarLinks
	// size is its files' bytes, sparse ones whole (a restore's space
	// warning).
	size int64
}

// tarEntriesIn lists the top-level entries of mnt the tar f streams carries (a spool's, a
// snapshot's decompressed on the way), sorted: a truncated archive fails here, before anything
// is emptied, and so does one carrying mnt itself (./), whose owner and mode are no entry's.
// Read here, not by tar -t, which takes a tar cut at a member boundary for complete, its last
// member's zeros (a sparse file, a database's pages) passing for the end-of-archive blocks. A
// member's name must be a plain path (storage/x, ./storage/x: no ././, //, or /./), so that
// each entry's extraction selects its members by name (tarEntry.forms), and an entry is a file
// or a directory, never both. A symbolic link may lead anywhere: it is the data, an app's
// absolute links included (review: a snapshot's made every restore refuse, and an export's its
// import); what a bind source makes of them is linkAtBind's.
func tarEntriesIn(f io.Reader) ([]tarEntry, error) { return readTar(context.Background(), f, nil) }

// readTar is tarEntriesIn, and with out set, writes every member it accepts to out again, as
// it checked it (tarWriter): what GNU tar extracts is then what was checked, the caller keeping
// the copy only when the whole passed. It ends when ctx does (an interrupt).
func readTar(ctx context.Context, f io.Reader, out *tarWriter) ([]tarEntry, error) {
	// archive/tar ends at its end-of-archive blocks and at a plain end
	// of file alike; only the first leaves a read that returned data
	// last.
	r := &endReader{r: f}
	tr := tar.NewReader(r)
	seen := map[string]*tarEntry{}
	dirs := map[string]bool{}
	var links tarLinks
	first := true
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		h, err := tr.Next()
		if err == io.EOF {
			if r.atEOF {
				return nil, errNoTarEnd
			}
			break
		}
		if err != nil {
			return nil, err
		}
		// A pax global header (git archive writes one) is no member, but
		// GNU tar applies its records to every member after it: a path or
		// a linkpath there renames members and retargets links these
		// checks never saw (storage/b -> a extracted as storage/evil ->
		// /etc/shadow, checked in devopsy-util:2). Only the first, and
		// only with what tar applies to nothing: the export's record
		// (images.ExportKey) and git's comment.
		if h.Typeflag == tar.TypeXGlobalHeader {
			if !first {
				return nil, fmt.Errorf("%w: a pax global header after the first member (tar applies it to every member after it)", errMember)
			}
			for k := range h.PAXRecords {
				if k != images.ExportKey && k != "comment" {
					return nil, fmt.Errorf("%w: a pax global header with %s (tar applies it to every member)", errMember, k)
				}
			}
			if out != nil {
				if err := out.global(h); err != nil {
					return nil, err
				}
			}
			first = false
			continue
		}
		first = false
		p := strings.TrimPrefix(h.Name, "./")
		if p == "" || p == "." || p == "./" {
			return nil, fmt.Errorf("%w: %s is mnt itself: a tar of its entries carries them alone (tar -C mnt -cf - <entry>...)", errOutside, h.Name)
		}
		top, err := tarMember(h, p)
		if err != nil {
			return nil, err
		}
		if strings.TrimSuffix(p, "/") != path.Clean(p) {
			return nil, fmt.Errorf("%w: %s is no plain path (tar -C mnt -cf - <entry>... writes them)", errMember, h.Name)
		}
		links.add(h, path.Clean(p))
		e := seen[top]
		if e == nil {
			e = &tarEntry{name: top}
			seen[top] = e
		}
		if form := strings.TrimSuffix(h.Name, "/")[:len(h.Name)-len(p)+len(top)]; !slices.Contains(e.forms, form) {
			e.forms = append(e.forms, form)
		}
		if h.Typeflag == tar.TypeSymlink {
			e.links = append(e.links, path.Clean(p))
		}
		if h.Typeflag == tar.TypeReg || h.Typeflag == tar.TypeRegA || h.Typeflag == tar.TypeGNUSparse {
			e.size += h.Size
		}
		if strings.TrimSuffix(p, "/") == top && h.Typeflag != tar.TypeDir {
			e.file = true
		} else {
			dirs[top] = true
		}
		if e.file && dirs[top] {
			return nil, fmt.Errorf("%w: mnt/%s is a file and a directory in the tar", errMember, top)
		}
		if out != nil {
			if err := out.member(h, tr); err != nil {
				return nil, err
			}
		}
	}
	if err := links.check(); err != nil {
		return nil, err
	}
	if out != nil {
		if err := out.close(); err != nil {
			return nil, err
		}
	}
	var entries []tarEntry
	for _, e := range seen {
		e.tar = &links
		entries = append(entries, *e)
	}
	slices.SortFunc(entries, func(a, b tarEntry) int { return strings.Compare(a.name, b.name) })
	return entries, nil
}

// tarLinks are the members of an import's tar as links see them, for a
// check of the whole tar once it is read (check) and a walk through its
// links (walkMnt): a target judged alone, lexically, is right only while
// no component of the way is a link. storage/x -> . plus storage/w ->
// x/x/../../etc/shadow is storage/etc/shadow to path.Clean, and
// /etc/shadow on the host (review of 2026-10-23, round 4).
type tarLinks struct {
	// names counts the members of each name (clean, without ./).
	names map[string]int
	// symlinks are the symbolic links, name to target; hard the hard
	// links, name to target.
	symlinks, hard map[string]string
	// header is a member's name as the tar writes it, for messages.
	header map[string]string
}

// add records the member h, its name clean.
func (l *tarLinks) add(h *tar.Header, clean string) {
	if l.names == nil {
		l.names, l.symlinks, l.hard, l.header = map[string]int{}, map[string]string{}, map[string]string{}, map[string]string{}
	}
	l.names[clean]++
	switch h.Typeflag {
	case tar.TypeSymlink:
		l.symlinks[clean] = h.Linkname
	case tar.TypeLink:
		l.hard[clean] = path.Clean(strings.TrimPrefix(h.Linkname, "./"))
	default:
		return
	}
	l.header[clean] = h.Name
}

// maxLinks is how many links a walk follows (walkMnt): Linux's own
// limit for one path, so a longer chain is one the kernel would not
// follow either.
const maxLinks = 40

// check refuses the members a link would put elsewhere than their names
// say (errOutside):
//
//   - a member below a symbolic link of the tar (storage/x/f with
//     storage/x a link), and a link with another member of its name: a
//     tar writes neither (tar never descends into a link), and then
//     every member's name is where it lands, so nothing is written
//     through a link;
//   - a hard link whose target is below a link, or is a symbolic link
//     itself: GNU tar links the symbolic link, whose relative target
//     then leads elsewhere from the hard link's directory.
//
// A symbolic link's target is not judged: it is the data, never
// followed by the extraction, which mounts its entry alone, so nothing
// of the host is in the way of a link; what the app makes of its links
// is its own, as a sync copies them (decided after review: an export's
// absolute links, storage/latest -> /app/storage/f, made its import
// refuse). A bind source through one is linkAtBind's.
func (l *tarLinks) check() error {
	under := func(name string) string {
		for i := range len(name) {
			if name[i] != '/' {
				continue
			}
			if _, ok := l.symlinks[name[:i]]; ok {
				return name[:i]
			}
		}
		return ""
	}
	for _, name := range slices.Sorted(maps.Keys(l.names)) {
		if link := under(name); link != "" {
			return fmt.Errorf("%w: %s is below the link %s", errOutside, name, l.header[link])
		}
		if _, ok := l.symlinks[name]; ok && l.names[name] > 1 {
			return fmt.Errorf("%w: %s is a link and another member of the same name", errOutside, l.header[name])
		}
	}
	for _, name := range slices.Sorted(maps.Keys(l.hard)) {
		target := l.hard[name]
		if link := under(target); link != "" {
			return fmt.Errorf("%w: %s is a hard link below the link %s", errOutside, l.header[name], l.header[link])
		}
		if _, ok := l.symlinks[target]; ok {
			return fmt.Errorf("%w: %s is a hard link to the link %s", errOutside, l.header[name], l.header[target])
		}
	}
	return nil
}

// walkMnt follows target from entry as the host resolves it in mnt,
// through the tar's symbolic links, its last component's too, and
// returns where it leads: the way may pass through mnt, a .. above the
// entry, but only back into entry (storage/public -> ../storage/v1),
// never into another entry or above mnt, nor follow more than maxLinks
// links, hops counting them (linkAtBind).
func (l *tarLinks) walkMnt(entry, target string, hops *int) ([]string, error) {
	return l.walkIn([]string{entry}, target, hops, entry)
}

func (l *tarLinks) walkIn(dir []string, target string, hops *int, entry string) ([]string, error) {
	if path.IsAbs(target) {
		return nil, errors.New("is absolute")
	}
	at := slices.Clone(dir)
	for _, c := range strings.Split(target, "/") {
		switch c {
		case "", ".":
			continue
		case "..":
			if entry != "" && len(at) <= 1 {
				if len(at) == 0 {
					return nil, fmt.Errorf("leads out of mnt/%s, above mnt", entry)
				}
				at = at[:0]
				continue
			}
			if len(at) <= 1 {
				return nil, fmt.Errorf("leads out of mnt/%s", at[0])
			}
			at = at[:len(at)-1]
			continue
		}
		if entry != "" && len(at) == 0 && c != entry {
			return nil, fmt.Errorf("leads out of mnt/%s, into mnt/%s", entry, c)
		}
		at = append(at, c)
		link, ok := l.symlinks[strings.Join(at, "/")]
		if !ok {
			continue
		}
		if *hops++; *hops > maxLinks {
			return nil, fmt.Errorf("follows more than %d links", maxLinks)
		}
		var err error
		if at, err = l.walkIn(at[:len(at)-1], link, hops, entry); err != nil {
			return nil, err
		}
	}
	if entry != "" && len(at) == 0 {
		return nil, fmt.Errorf("leads out of mnt/%s, to mnt itself", entry)
	}
	return at, nil
}

// errOutside is a tar whose members reach out of the entries of mnt
// they are in: GNU tar extracts some through to another entry or out of
// mnt, refuses others only after the entries were emptied, and a link
// in place of an entry removes the directory a container bind-mounts.
var errOutside = errors.New("a member reaching out of its entry")

// errMember is a tar member devopsy never extracts, wherever it is: a
// device node, which GNU tar as root makes on the host (bind mounts are
// not nodev) for the owners' step to give to the entry's owner, a block
// device of the server's disk the raw disk for that UID; a FIFO, which
// a tar of data never needs either. Only files, directories and links
// pass (tarTypes).
var errMember = errors.New("a member devopsy does not extract")

// tarTypes are the member types an mnt import extracts.
var tarTypes = []byte{tar.TypeReg, tar.TypeRegA, tar.TypeGNUSparse, tar.TypeCont, tar.TypeDir, tar.TypeSymlink, tar.TypeLink}

// tarMember checks a member (p, its name without ./) stays in its
// top-level entry of mnt, and returns that entry. A path or a hard link
// out of its entry (into another entry too), and a top-level entry that
// is no directory or file, are errOutside; a member of another type than
// tarTypes (a device node, a FIFO) is errMember. A symbolic link's
// target is not judged (tarLinks.check).
func tarMember(h *tar.Header, p string) (top string, err error) {
	outside := func() (string, error) { return "", fmt.Errorf("%w: %s", errOutside, h.Name) }
	if !slices.Contains(tarTypes, h.Typeflag) {
		kind := map[byte]string{tar.TypeBlock: "a block device", tar.TypeChar: "a character device", tar.TypeFifo: "a FIFO"}[h.Typeflag]
		if kind == "" {
			kind = fmt.Sprintf("of type %q", h.Typeflag)
		}
		return "", fmt.Errorf("%w: %s is %s, which a tar of data never needs", errMember, h.Name, kind)
	}
	// GNU tar reads a name to its NUL, as C does, where archive/tar reads it whole.
	if strings.ContainsRune(h.Name, 0) || strings.ContainsRune(h.Linkname, 0) {
		return "", fmt.Errorf("%w: %q holds a NUL, where tar reads a name's end", errMember, h.Name)
	}
	if path.IsAbs(p) || slices.Contains(strings.Split(p, "/"), "..") {
		return outside()
	}
	clean := path.Clean(p)
	top, _, nested := strings.Cut(clean, "/")
	if !nested && h.Typeflag != tar.TypeDir && h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeGNUSparse {
		return outside()
	}
	if h.Typeflag != tar.TypeLink {
		return top, nil
	}
	if path.IsAbs(h.Linkname) || slices.Contains(strings.Split(h.Linkname, "/"), "..") {
		return outside()
	}
	target := path.Clean(strings.TrimPrefix(h.Linkname, "./"))
	if t, _, _ := strings.Cut(target, "/"); t != top {
		return "", fmt.Errorf("%w: %s links into %s", errOutside, h.Name, t)
	}
	return top, nil
}

// endReader reads r and says whether its last read found the end of
// file with nothing read.
type endReader struct {
	r     io.Reader
	atEOF bool
}

func (e *endReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	e.atEOF = n == 0 && err == io.EOF
	return n, err
}
