package remote

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// linkedSSHDHost is sshdHost with a directory on the way to sshd's drop-in a link, as a site
// keeps sshd's config elsewhere (a volume that outlives the machine, a configuration tool's
// tree), linked naming which: "drop-ins" for /etc/ssh/sshd_config.d and "config" for /etc/ssh
// itself, each an absolute link to a directory outside /etc/ssh (under the test's host root,
// where a chroot's /srv is); "drop-ins, relative" for /etc/ssh/sshd_config.d a relative link to
// a directory beside /etc/ssh; "" for neither (a control). It returns the host, its bin, and
// the directory that really holds the drop-ins.
func linkedSSHDHost(t *testing.T, sshd, linked string) (host, bin, dropIns string) {
	t.Helper()
	host, bin = sshdHost(t, sshd, time.Now().Add(-time.Hour))
	ssh := filepath.Join(host, "etc", "ssh")
	dropIns = filepath.Join(host, filepath.Dir(DoorSSHDropIn))
	write(t, filepath.Join(ssh, "sshd_config"), "Include /etc/ssh/sshd_config.d/*.conf\n")
	// move puts dir at real and leaves a link to it, by target, where it was.
	move := func(dir, real, target string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(real), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(dir, real); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, dir); err != nil {
			t.Fatal(err)
		}
	}
	switch linked {
	case "drop-ins":
		real := filepath.Join(host, "srv", "sshd.d")
		move(dropIns, real, real)
		dropIns = real
	case "drop-ins, relative":
		real := filepath.Join(host, "etc", "ssh-site.d")
		move(dropIns, real, "../ssh-site.d")
		dropIns = real
	case "config":
		real := filepath.Join(host, "srv", "ssh")
		move(ssh, real, real)
		dropIns = filepath.Join(real, filepath.Base(dropIns))
	case "":
	default:
		t.Fatalf("no such link: %q", linked)
	}
	return host, bin, dropIns
}

// fileAsItIs is a file's time, mode and text, by which one left as it was is told.
func fileAsItIs(path string) string {
	fi, err := os.Lstat(path)
	if err != nil {
		return "gone: " + err.Error()
	}
	return fi.ModTime().Format(time.RFC3339Nano) + " " + fi.Mode().String() + " " + readFile(path)
}

// BUG (review 7): sshd's check of devopsy's drop-in writes the host's own drop-in where a
// directory on the way to it is a link (/etc/ssh/sshd_config.d, or /etc/ssh itself, a link to a
// directory elsewhere). cp -a copies such a link as a link, so the "copy" on the tmpfs leads
// back to the host's real directory, and the check's rm -f and its write of devopsy's text land
// there, before sshd judged anything: the read changes the host, and the run that sshd refuses
// says "devopsy changed nothing" over a drop-in it replaced, with no sshd reloaded for it. With
// the real unshare, mount and cp, in a throwaway container: `ln -s /srv/sshd.d
// /etc/ssh/sshd_config.d`, the check, and /srv/sshd.d/devopsy.conf holds devopsy's text with a
// new time. In production the facts' read binds the host's root read-only, which turns the
// write into a check that could not run ("rm: cannot remove
// '/tmp/devopsy-ssh/sshd_config.d/devopsy.conf': Read-only file system", so the pieces are
// refused there for good), but only where Docker makes that bind read-only through its other
// mounts too (a kernel from 5.12 on): on an older one a link to a directory on another mount
// is written by the read, --server-info's included.
//
// The check, in the read and in the pieces' run before anything is written, leaves the host's
// drop-in as it was, its text and its time, wherever sshd's config really is.
func TestDoorDropInCheckWritesNothingThroughALinkedDirectory(t *testing.T) {
	t.Parallel()
	const admins = "# the admin's\nMatch Group devopsy-projects\n\tAuthorizedKeysFile none\n"
	past := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	for _, c := range []struct{ name, linked string }{
		// The control: a plain /etc/ssh/sshd_config.d, which the check leaves as it was.
		{"the control, plain directories", ""},
		{"/etc/ssh/sshd_config.d a link to a directory elsewhere", "drop-ins"},
		{"/etc/ssh a link to a directory elsewhere", "config"},
	} {
		// sshd refuses a file of the admin's, whatever the drop-in says: nothing is to be written.
		host, bin, dropIns := linkedSSHDHost(t, refusesAnotherFile, c.linked)
		drop := filepath.Join(dropIns, filepath.Base(DoorSSHDropIn))
		asItWas := func() {
			t.Helper()
			write(t, drop, admins)
			if err := os.Chtimes(drop, past, past); err != nil {
				t.Fatal(err)
			}
		}
		asItWas()
		before := fileAsItIs(drop)
		h := dropInRead(t, host, bin)
		if after := fileAsItIs(drop); after != before {
			t.Errorf("%s: the read's check changed the host's drop-in (refused %q, unchecked %q):\nbefore: %q\nafter:  %q", c.name, h.DropInRefuses, h.DropInUnchecked, before, after)
			// As it was again, so the run below is judged on its own.
			asItWas()
		}
		out, code := dropInRun(t, host, bin)
		// The control: the run refuses, and says it changed nothing.
		if code != RootSaid || !strings.Contains(out, "devopsy changed nothing") {
			t.Fatalf("%s: the control, a run sshd refuses (%d):\n%s", c.name, code, out)
		}
		if after := fileAsItIs(drop); after != before {
			t.Errorf("%s: the run said it changed nothing, and the host's drop-in is not as it was:\nbefore: %q\nafter:  %q\n%s", c.name, before, after, out)
		}
	}
}

// BUG (review 7): on a host whose /etc/ssh/sshd_config.d is a link to a directory elsewhere
// the check cannot run at all, so the setup refuses the door's pieces there for good, in words
// that name a path the host does not have: with a relative link, "mkdir: cannot create
// directory '/tmp/devopsy-ssh/sshd_config.d': File exists" (the link, copied as a link, names
// nothing from the tmpfs), as here; with an absolute one, on the read-only root of the facts'
// read, "rm: cannot remove '/tmp/devopsy-ssh/sshd_config.d/devopsy.conf': Read-only file
// system" (the check led back to the host, the test above). Both seen with the real unshare,
// mount and cp in a throwaway container. Before the check moved to a copy such a host was set
// up as any other, and put still writes the drop-in through the link.
//
// The read's check gives sshd's verdict there: sshd takes devopsy's drop-in, so the plan goes.
func TestDoorDropInCheckJudgesADropInBehindALinkedDirectory(t *testing.T) {
	t.Parallel()
	const takesAll = `case $1 in -T) echo "pidfile /run/sshd.pid" ;; esac`
	for _, c := range []struct{ name, linked string }{
		// The control: a plain /etc/ssh/sshd_config.d, checked.
		{"the control, plain directories", ""},
		{"/etc/ssh/sshd_config.d a relative link to a directory beside /etc/ssh", "drop-ins, relative"},
	} {
		host, bin, dropIns := linkedSSHDHost(t, takesAll, c.linked)
		h := dropInRead(t, host, bin)
		if !h.DropInTakes || h.DropInUnchecked != "" {
			t.Errorf("%s: sshd takes devopsy's drop-in, and the read's check says takes %v, refused %q, unchecked %q", c.name, h.DropInTakes, h.DropInRefuses, h.DropInUnchecked)
		}
		if _, err := os.Lstat(filepath.Join(dropIns, filepath.Base(DoorSSHDropIn))); err == nil {
			t.Errorf("%s: the read's check wrote the host's drop-in", c.name)
		}
		// The run writes it there, through the link, as put writes any piece.
		if out, code := dropInRun(t, host, bin); code != 0 || readFile(filepath.Join(dropIns, filepath.Base(DoorSSHDropIn))) != doorDropInPiece("deploy", "/opt/bin/devopsy").Text {
			t.Errorf("%s: a drop-in sshd takes not written by the run (%d):\n%s", c.name, code, out)
		}
	}
}
