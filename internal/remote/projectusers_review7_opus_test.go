package remote

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// BUG (review 7): sshd's check of devopsy's drop-in copies /etc/ssh with cp -a, which keeps a
// link a link, so where /etc/ssh or sshd_config.d is a link (a configuration tool's) the copy's
// path to the drop-in leads out of the copy. An absolute link has the check write devopsy's
// drop-in onto the host itself, replacing the admin's file there: in the facts' read only the
// read-only bind of the host's root stops it, so the read refuses the pieces as a check it
// could not make, in words naming a path of its copy; the pieces' run, whose root is writable,
// writes it and then says devopsy changed nothing. A relative link leads to nothing in the copy,
// so both refuse as a check they could not make. put writes through such a link, and sshd reads
// the drop-in there, so the check should judge the drop-in there too, never refuse it, and write
// nothing of the host. The read's read-only root is played by the link's target's directories
// made unwritable while it runs (as a user other than root, as the checks run).
func TestReview7DropInCheckThroughALinkedDirectory(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		linked   string // the directory that is a link, under the host root
		absolute bool
	}{
		"sshd_config.d, an absolute link": {linked: "etc/ssh/sshd_config.d", absolute: true},
		"sshd_config.d, a relative link":  {linked: "etc/ssh/sshd_config.d"},
		"/etc/ssh, an absolute link":      {linked: "etc/ssh", absolute: true},
		"/etc/ssh, a relative link":       {linked: "etc/ssh"},
	} {
		host, bin := sshdHost(t, refusesAnotherFile, time.Now().Add(-time.Hour))
		write(t, filepath.Join(host, "etc", "ssh", "sshd_config"), "Include /etc/ssh/sshd_config.d/*.conf\n")
		write(t, filepath.Join(host, DoorSSHDropIn), "# the admin's\n")
		// The linked directory moved out of /etc/ssh, a link to it in its place.
		at := filepath.Join(host, c.linked)
		target := filepath.Join(host, "etc", filepath.Base(c.linked)+"-site")
		if err := os.Rename(at, target); err != nil {
			t.Fatal(err)
		}
		to, err := filepath.Rel(filepath.Dir(at), target)
		if err != nil {
			t.Fatal(err)
		}
		if c.absolute {
			to = target
		}
		if err := os.Symlink(to, at); err != nil {
			t.Fatal(err)
		}
		writable := func(on bool) {
			mode := fs.FileMode(0o555)
			if on {
				mode = 0o755
			}
			_ = filepath.WalkDir(target, func(p string, d fs.DirEntry, err error) error {
				if err == nil && d.IsDir() {
					_ = os.Chmod(p, mode)
				}
				return nil
			})
		}
		t.Cleanup(func() { writable(true) })

		writable(false)
		before := hostTree(t, host)
		h := dropInRead(t, host, bin)
		if h.DropInUnchecked != "" || !strings.Contains(h.DropInRefuses, "zz.conf") {
			t.Errorf("%s: the read's check, sshd refusing another file whatever the drop-in: %+v", name, h)
		}
		if after := hostTree(t, host); after != before {
			t.Errorf("%s: the read changed the host:\nbefore:\n%safter:\n%s", name, before, after)
		}
		writable(true)

		before = hostTree(t, host)
		out, code := dropInRun(t, host, bin)
		if code != RootSaid || !strings.Contains(out, "zz.conf") || !strings.Contains(out, "devopsy changed nothing") {
			t.Errorf("%s: the run's refusal (%d) not said with sshd's words:\n%s", name, code, out)
		}
		if after := hostTree(t, host); after != before {
			t.Errorf("%s: the run, which says it changed nothing, changed the host:\nbefore:\n%safter:\n%s", name, before, after)
		}
	}
}

// BUG (review 7): the pieces' run leaves its reload's mark in the host's /run when systemd
// refuses the reload: the mark is made right before the reload, and since the try's EXIT trap
// (drop_in_end, which removed it whatever ended the run) went with the try, the only trap that
// removes it is set once the reload went through. Each refused reload leaves another
// /run/devopsy-sshd-reload.* on the host.
func TestReview7PiecesRunLeavesNoMarkOfAReloadRefused(t *testing.T) {
	t.Parallel()
	host, bin := sshdHost(t, `case $1 in -T) echo "pidfile /run/sshd.pid" ;; esac`, time.Now().Add(-time.Hour))
	writeFakes(t, bin, map[string]string{"systemctl": `case "$*" in
  "show --type=service --state=active -p Id -p MainPID *") printf 'MainPID=4242\nId=ssh.service\n' ;;
  "show -p ExecStart --value ssh.service") echo '{ path=/usr/sbin/sshd ; argv[]=/usr/sbin/sshd -D }' ;;
  "show -p MainPID --value ssh.service") echo 4242 ;;
  "show -p ActiveState --value ssh.service") echo active ;;
  "reload ssh.service") echo "Job for ssh.service failed" >&2; exit 1 ;;
esac`})
	out, code := dropInRun(t, host, bin)
	// The control: the drop-in written, its reload refused.
	if code != RootSaid || !strings.Contains(out, "systemd did not reload ssh.service") {
		t.Fatalf("the control, a reload refused (%d):\n%s", code, out)
	}
	if left, _ := filepath.Glob(filepath.Join(host, "run", "devopsy-sshd-reload.*")); len(left) > 0 {
		t.Errorf("a reload refused left its mark on the host: %v", left)
	}
}
