package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/compose-spec/compose-go/v2/dotenv"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/pathlock"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/setup"
	"github.com/hanoii/devopsy-cli/internal/testfile"
	"github.com/hanoii/devopsy-cli/internal/uids"
	"golang.org/x/sys/unix"
)

// utilScripts are the util containers' scripts by name, as the code calls them: what
// a project user's door must take, or its release fails at runtime.
var utilScripts = map[string]string{
	"exportTarScript": exportTarScript, "reflinkProbeScript": reflinkProbeScript, "snapshotTarScript": snapshotTarScript,
	"spaceProbeScript": spaceProbeScript, "ownEntry": ownEntry, "ownVolumeRoot": ownVolumeRoot, "volumeRoots": volumeRoots, "emptyAndExtract": emptyAndExtract, "shareScript": shareScript,
	"rsyncDaemonScript": rsyncDaemonScript, "restoreStreamScript": restoreStreamScript, "receiveScript": receiveScript,
}

// TestDoorKnowsDevopsysUtilScripts fails when devopsy runs a util container whose
// script the door does not take. A script is one of doorKnown's, by value.
func TestDoorKnowsDevopsysUtilScripts(t *testing.T) {
	t.Parallel()
	known := doorKnown()
	scripts := []string{known.Owners, known.VolumeOwner, known.VolumeRoots, known.Export, known.Import, known.ReflinkProbe, known.SnapshotTar, known.Space, known.Share, known.Daemon, known.Restore, known.Receive}
	for name, script := range utilScripts {
		if !slices.Contains(scripts, script) {
			t.Errorf("%s is not in doorKnown", name)
		}
	}
	found := 0
	walkSources(t, ".", func(fset *token.FileSet, args []ast.Expr) {
		for i := 0; i+3 < len(args); i++ {
			image, ok := args[i].(*ast.SelectorExpr)
			a, aok := args[i+1].(*ast.BasicLit)
			b, bok := args[i+2].(*ast.BasicLit)
			if !ok || image.Sel.Name != "UtilImage" || !aok || !bok || a.Value != `"sh"` || b.Value != `"-c"` {
				continue
			}
			found++
			switch s := args[i+3].(type) {
			case *ast.Ident:
				if _, ok := utilScripts[s.Name]; !ok {
					t.Errorf("%s: a util container's script %s is not in utilScripts", fset.Position(s.Pos()), s.Name)
				}
			case *ast.CallExpr:
				// Computed from a project's labels: its form is checked (TestDoorTakesComputedForms).
				if id, ok := s.Fun.(*ast.Ident); !ok || id.Name != "cloneScript" {
					t.Errorf("%s: a util container's script is computed: name it", fset.Position(s.Pos()))
				}
			default:
				t.Errorf("%s: a util container's script is written in place: name it", fset.Position(s.Pos()))
			}
		}
	})
	if found < 5 {
		t.Errorf("found %d scripts: the test no longer sees them", found)
	}
}

// doorVerbs are Docker's commands the door answers, or says why it has no need to.
var doorVerbs = map[string]string{
	"build": "", "compose": "", "exec": "", "image": "", "inspect": "", "login": "", "network": "", "ps": "", "pull": "", "rm": "", "run": "",
	"tag": "", "version": "", "volume": "", "__complete": "",
	"buildx": "--context-hash, local; --server-setup, --gc and the deploy user's --server-ready, the deploy user's", "info": "--server-info, --server-setup and the deploy user's --server-ready, the admin's", "system": "--server-info, the admin's; --gc, the deploy user's",
	"builder": "--gc, the deploy user's", "container": "--gc and the door's own builder, the deploy user's", "context": "--gc, the deploy user's", "not": "a message",
	"stop": "a project user's builder's stopper and --gc, the deploy user's",
}

// TestDoorKnowsDevopsysDockerCommands fails when devopsy calls a Docker command the
// door has no answer for: a project user's release would then fail there. It reads
// devopsy's calls of docker and its scripts' lines; a new command goes in doorVerbs.
func TestDoorKnowsDevopsysDockerCommands(t *testing.T) {
	t.Parallel()
	inScript := regexp.MustCompile(`(?m)(?:^\s*|[;&|(]\s*)docker ([a-z_-]+)`)
	see := func(fset *token.FileSet, args []ast.Expr) {
		for i, arg := range args {
			lit, ok := arg.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				continue
			}
			text, err := strconv.Unquote(lit.Value)
			if err != nil {
				continue
			}
			verbs := []string{}
			// exec.Command("docker", "<verb>", ...), and a helper's first word.
			if text == "docker" && i+1 < len(args) {
				if next, ok := args[i+1].(*ast.BasicLit); ok && next.Kind == token.STRING {
					if v, err := strconv.Unquote(next.Value); err == nil {
						verbs = append(verbs, v)
					}
				}
			}
			for _, m := range inScript.FindAllStringSubmatch(text, -1) {
				if !strings.Contains(text, " %") {
					verbs = append(verbs, m[1])
				}
			}
			for _, v := range verbs {
				if _, ok := doorVerbs[v]; !ok && !strings.Contains(text, "devopsy: ") {
					t.Errorf("%s: docker %s: the door has no answer: add it, or say why in doorVerbs", fset.Position(lit.Pos()), v)
				}
			}
		}
	}
	for _, dir := range []string{".", "../../internal/remote", "../../internal/cli", "../../internal/images"} {
		walkSources(t, dir, see)
	}
}

// walkSources calls see with the arguments of every call and list in dir's code.
func walkSources(t *testing.T, dir string, see func(*token.FileSet, []ast.Expr)) {
	t.Helper()
	fset := token.NewFileSet()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch v := n.(type) {
			case *ast.CallExpr:
				see(fset, v.Args)
			case *ast.CompositeLit:
				see(fset, v.Elts)
			}
			return true
		})
	}
}

// The forms the door checks of what devopsy computes, against what it computes: a change
// to either side alone would otherwise fail only in a project user's release.
func TestDoorTakesComputedForms(t *testing.T) {
	t.Parallel()
	d := dataSet{entries: []string{"storage"}, volumes: []cli.Volume{{Key: "db", Name: "shop-prod_db"}}}
	if script := cloneScript(d); !door.CloneScriptForm(script) {
		t.Errorf("the door does not take devopsy's own clone:\n%s", script)
	}
	p := door.Policy{Project: "shop", User: "devopsy-shop", Space: "/space", Tree: "/home/devopsy-shop/shop", ProjectUIDs: []uint32{2000000123, 1900000123}}
	daemon := []string{"run", "--rm", "-d", "--network", "none", "-e", "RSYNCD_CONF=" + rsyncdConf([]string{"storage", "app.ini"}, []string{"app.ini"}, []string{"db"}),
		"-v", "/space/mnt/shop-prod:/mnt:ro", "-v", "shop-prod_db:/vol/db:ro", remote.UtilImage, "sh", "-c", rsyncDaemonScript}
	if _, err := door.Decide(daemon, p, nil, doorTestHost{}, doorKnown()); err != nil {
		t.Errorf("the door does not take devopsy's own rsync daemon: %v", err)
	}
	child := []childService{{Dirs: []string{"storage", "app.ini"}, Volumes: []string{"db"}, Owners: map[string]string{"storage": "2000000123:2000000123"}}}
	c := newContainer("sync", "shop-dev", "1.abcdef-receive", remote.SyncTask("1.abcdef"))
	for _, r := range []syncReceive{{Entry: "storage"}, {Entry: "app.ini", File: true}, {Volume: "db"}} {
		plan, err := planReceive(&r, child, uids.Map{Env: 2000000123, Project: 1900000123}, "/space/mnt/shop-dev", "shop-dev", false)
		if err != nil {
			t.Fatalf("%+v: %v", r, err)
		}
		if _, err := door.Decide(receiveRun(c, plan), p, nil, doorTestHost{}, doorKnown()); err != nil {
			t.Errorf("the door does not take devopsy's own receive of %+v: %v", r, err)
		}
	}
}

// doorTestHost takes every path as it says.
type doorTestHost struct{}

func (doorTestHost) Real(p string) (string, error)           { return filepath.Clean(p), nil }
func (doorTestHost) Seal(p string) (string, error)           { return p, nil }
func (doorTestHost) Within(root, rel string) error           { return nil }
func (doorTestHost) IsDir(string) bool                       { return false }
func (doorTestHost) CopyIn(p string, _ bool) (string, error) { return p, nil }
func (doorTestHost) WorkDir() (string, error)                { return "/space/work/x", nil }

// TestRunDoorRead is the project user's side, on real files, as sudo runs it: the binary,
// since its doorEnvironment clears the whole process's environment, which in this test
// binary would leave every parallel test without TMPDIR (macOS's /tmp then gives new files
// the group wheel, not the user's).
func TestRunDoorRead(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	f := filepath.Join(dir, "f")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	read := func(args ...string) int {
		cmd := exec.Command(binary, append([]string{doorReadFlag}, args...)...)
		cmd.Env = []string{"PATH=/usr/bin:/bin"}
		_ = cmd.Run()
		return cmd.ProcessState.ExitCode()
	}
	if code := read("nothing-known", f); code != 2 {
		t.Errorf("an unknown read: %d", code)
	}
	if code := read("isdir", dir); code != 0 {
		t.Errorf("isdir of a directory: %d", code)
	}
	if code := read("isdir", f); code != 1 {
		t.Errorf("isdir of a file: %d", code)
	}
	// cut, the start after a shutdown's: what a cut left in the environment, a line.
	cutRead := func(base string) string {
		cmd := exec.Command(binary, doorReadFlag, "cut", base)
		cmd.Env = []string{"PATH=/usr/bin:/bin"}
		out, _ := cmd.Output()
		return string(out)
	}
	if got := cutRead(dir); got != "\n" {
		t.Errorf("cut of an environment no operation was cut in: %q", got)
	}
	write(t, filepath.Join(dir, remote.SyncIncompleteFile), "2026-01-01T00:00:00Z\tcopy\tvm1:prod\n", 0o600)
	if got := cutRead(dir); got != cutSync+"\n" {
		t.Errorf("cut of an environment a sync left its mark in: %q", got)
	}
	if code := read("remove", f); code != 0 {
		t.Errorf("remove: %d", code)
	}
	if _, err := os.Stat(f); !os.IsNotExist(err) {
		t.Error(strconv.Quote(f) + " is still there")
	}
}

// A copy holds no link: Real resolves a path and the tar comes later, by the project user's
// rights. Swapped for a link between the two, the copy would be that link, in a path of the
// deploy user's, and Docker follows it at the bind: a sealed copy would reach the host's
// files, a CopyIn would do so from a root util container.
//
// Not parallel: it sets PATH, for a sudo that answers as a swapped tree would.
func TestDoorCopiesHoldNoLink(t *testing.T) {
	bin, tree := t.TempDir(), t.TempDir()
	for name, script := range map[string]string{
		"sudo":    "#!/bin/sh\nexec tar -C " + tree + " -cf - x\n",
		"setfacl": "#!/bin/sh\nexit 0\n",
	} {
		if err := testfile.Write(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.Symlink("/etc", filepath.Join(tree, "x")); err != nil {
		t.Fatal(err)
	}
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: t.TempDir()}}
	check := func(what, got string, err error) {
		t.Helper()
		if err != nil {
			return
		}
		if fi, lerr := os.Lstat(got); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
			t.Errorf("%s is a link: %s", what, got)
		}
	}
	sealed, err := side.Seal(filepath.Join(tree, "x"))
	check("a sealed copy", sealed, err)
	copied, err := side.CopyIn(filepath.Join(tree, "x"), true)
	check("a copy for a root container", copied, err)
}

// A sealed copy holds whatever the path is named, dir included: the copy lands in a directory
// of the door's own, apart from the names the door then uses beside it.
//
// Not parallel: it sets PATH, for a sudo that answers with the tree's tar.
func TestDoorSealsAPathOfAnyName(t *testing.T) {
	bin, tree := t.TempDir(), t.TempDir()
	if err := testfile.Write(filepath.Join(bin, "sudo"), []byte("#!/bin/sh\nexec tar -C "+tree+" -cf - dir\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	write(t, filepath.Join(tree, "dir", "f"), "content\n", 0o644)
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: t.TempDir()}}
	sealed, err := side.Seal(filepath.Join(tree, "dir"))
	if err != nil {
		t.Fatalf("a path named dir: %v", err)
	}
	if got := readString(filepath.Join(sealed, "f")); got != "content\n" {
		t.Errorf("the sealed copy holds %q", got)
	}
}

// The door keeps `--profile *`, which devopsy asks for a release's pull
// (remote.ProfilePull), its failure report and --destroy: it drops what composeProfile does
// not match, without a word, and a service under a profile would then not be pulled, listed
// or taken down.
func TestDoorKeepsTheStarProfile(t *testing.T) {
	t.Parallel()
	if !composeProfile.MatchString("*") {
		t.Error("--profile * is dropped on the door's side")
	}
}

// A down by name, with no file to check, takes only this project's name and the flags a
// down may have: with another's it would take that project's containers and data.
func TestDoorDownsOnlyItsOwnName(t *testing.T) {
	t.Parallel()
	side := &doorSide{policy: door.Policy{Project: "shop", Others: []string{"shop-two"}}, real: "/nonexistent"}
	for _, c := range []struct {
		name  string
		flags []string
	}{
		{"other-prod", nil},
		{"shop-two-prod", nil},
		{"../shop-prod", nil},
		{"shop-prod", []string{"--rmi", "all"}},
		{"shop-prod", []string{"--project-directory", "/"}},
	} {
		if code := side.downProject(c.name, c.flags); code == 0 {
			t.Errorf("%s %v: not refused", c.name, c.flags)
		}
	}
}

// With nothing behind the door, shared/mnt is a plain directory, as ever, and one
// already there stays what it is.
func TestRunMntReady(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	if err := os.Mkdir(filepath.Join(base, "shared"), 0o755); err != nil {
		t.Fatal(err)
	}
	mnt := filepath.Join(base, "shared", "mnt")
	if code := runMntReady([]string{base}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	fi, err := os.Lstat(mnt)
	if err != nil || !fi.IsDir() {
		t.Fatalf("not a directory: %v, %v", fi, err)
	}
	other := filepath.Join(base, "elsewhere")
	if err := os.Mkdir(other, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(mnt); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, mnt); err != nil {
		t.Fatal(err)
	}
	if code := runMntReady([]string{base}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if got, _ := os.Readlink(mnt); got != other {
		t.Errorf("a link there became %q", got)
	}
	if code := runMntReady(nil); code != 2 {
		t.Errorf("no argument: %d", code)
	}
}

// A refusal of the door's at --mnt-ready (W0002, an unguarded space) reaches a project user's
// release as the door said it: its code the first line's, its detail with one prefix, no word
// of the ask's own around it. The ask is quiet, so the client gives the door a token of its own,
// never the session's, and only the lines the door proved with it are said as devopsy's: the
// same words unproven stay words inside the client's error. Any other words the door's stderr
// held (sudo's own warning, a tool the door ran) show too, the ask a refusal still: no warning
// and no error is ever hidden.
func TestMntReadyPassesTheDoorsRefusalOn(t *testing.T) {
	t.Parallel()
	if reachesDocker() {
		t.Skip("this user reaches Docker, so --mnt-ready asks no door")
	}
	var said strings.Builder
	report.New(&said, false, 0).SayForAdmin(report.ErrorLevel, report.SpaceUnguarded)
	bin := t.TempDir()
	write(t, filepath.Join(bin, "said"), said.String(), 0o644)
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\necho \"${"+remote.ProofEnv+":-}\" >'"+filepath.Join(bin, "token")+"'\n"+
		"[ -z \"${FAKE_UNPROVEN:-}\" ] || unset "+remote.ProofEnv+"\n[ -z \"${FAKE_SUDO_WARNS:-}\" ] || echo \"$FAKE_SUDO_WARNS\" >&2\n"+doorSays(filepath.Join(bin, "said"))+"exit 2\n", 0o755)
	dir := t.TempDir()
	env := []string{"PATH=" + bin + ":" + fakeBin(t) + ":/usr/bin:/bin", remote.ProofEnv + "=" + proofToken}
	out, code := runDevopsy(t, dir, env, remote.MntReadyFlag, dir)
	token := strings.TrimSpace(readString(filepath.Join(bin, "token")))
	lines := strings.Split(strings.TrimSuffix(said.String(), "\n"), "\n")
	want := "[P:" + strings.Join(lines, "][P:") + "]"
	if got := readProven([]byte(out), proofToken); code != 1 || got != want || !report.ValidToken(token) || token == proofToken {
		t.Errorf("the door's W0002 through --mnt-ready (%d, the door's token %q): read %q, want the door's lines as it said them, proven: %q", code, token, got, want)
	}
	// Unproven, the same words are a refusal still, inside the client's own error line.
	out, code = runDevopsy(t, dir, append(env, "FAKE_UNPROVEN=1"), remote.MntReadyFlag, dir)
	got := readProven([]byte(out), proofToken)
	if code != 1 || !strings.HasPrefix(got, "[P:"+report.Line(report.ErrorLevel, "the door refused: "+lines[0])) || strings.Count(got, "[P:") != 1 || fileExists(filepath.Join(dir, "shared", "mnt")) {
		t.Errorf("the door's words unproven (%d): read %q", code, got)
	}
	// Sudo's own warning before the door's proven refusal shows too.
	const warning = "sudo: unable to resolve host vm1: Name or service not known"
	if out, code := runDevopsy(t, dir, append(env, "FAKE_SUDO_WARNS="+warning), remote.MntReadyFlag, dir); code != 1 || !strings.Contains(out, warning) {
		t.Errorf("the door's refusal through --mnt-ready (%d) lost sudo's warning:\n%s", code, out)
	}
}

// doorSays is a fake sudo's lines saying file's lines on stderr as the door does: each framed with
// the token sudo's rule keeps for it (doorKept), plain where it got none.
func doorSays(file string) string {
	return "while IFS= read -r l; do if [ -n \"${" + remote.ProofEnv + ":-}\" ]; then printf '\\036%s:%s\\037%s\\n' \"$" + remote.ProofEnv + "\" \"$l\" \"$" + remote.ProofEnv + "\"; else printf '%s\\n' \"$l\"; fi; done <" + remote.Quote(file) + " >&2\n"
}

// doorFakes puts on PATH a sudo that answers reads as a project user's tree would, a
// setfacl that logs to the returned file, and a docker that logs its arguments, one per
// line, to the other. Whoever uses it is serial: it sets PATH.
func doorFakes(t *testing.T) (acl, docker string) {
	t.Helper()
	bin := t.TempDir()
	acl, docker = filepath.Join(bin, "acl.log"), filepath.Join(bin, "docker.log")
	for name, script := range map[string]string{
		// A read whose op has a slow-<op> file beside it answers nothing for 30 seconds, for its
		// bound to end it, and one with a fail-<op> file fails at once.
		"sudo": `#!/bin/sh
shift 5
op=$1; shift
[ ! -e "$(dirname "$0")/slow-$op" ] || exec sleep 30
[ ! -e "$(dirname "$0")/fail-$op" ] || exit 1
case $op in
  real) printf '%s\n' "$1" ;;
  isdir) [ -d "$1" ] ;;
  tar) exec tar -C "$(dirname "$1")" -cf - -- "$(basename "$1")" ;;
  copy) exec cp -- "$1" "$2" ;;
  cat) exec dd if=/dev/zero bs=65536 count=64 2>/dev/null ;;
  write) exec cat >/dev/null ;;
esac
`,
		"setfacl": "#!/bin/sh\necho \"$*\" >>" + acl + "\n",
		"docker":  "#!/bin/sh\nprintf '%s\\n' \"$@\" >" + docker + "\nprintf '1\\t/m\\n'\n",
	} {
		if err := testfile.Write(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return acl, docker
}

// `entries` makes nothing outside its mnt, though it takes a file not yet checked: with a
// name holding `..` the mnt would be anywhere, and as the deploy user it would give this
// user rX on a directory of its choice and make one inside, which that user writes.
// ~/.docker/cli-plugins is what the deploy user's next `docker compose` loads a plugin
// from, so this would be the socket.
//
// Not parallel: it sets PATH (doorFakes).
func TestDoorEntriesStayInItsMnt(t *testing.T) {
	doorFakes(t)
	root := t.TempDir()
	victim := filepath.Join(root, "victim")
	made := filepath.Join(victim, "cli-plugins")
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: filepath.Join(root, "space")}}
	side.entries(map[string]any{
		"name": "shop-x/../../../victim",
		"services": map[string]any{"web": map[string]any{"volumes": []any{
			map[string]any{"type": "bind", "source": made, "target": "/x"},
		}}},
	})
	if _, err := os.Stat(made); err == nil {
		t.Errorf("the door made %s, outside its space", made)
	}
}

// mark follows no link: it writes as the deploy user into a directory a root container
// filled, where a rsync or a tar can leave one, and through it the deploy user's file of
// the caller's choice would be overwritten with the id.
//
// Not parallel: it sets PATH (doorFakes).
func TestDoorMarkFollowsNoLink(t *testing.T) {
	doorFakes(t)
	root := t.TempDir()
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: filepath.Join(root, "space")}}
	dir := filepath.Join(side.policy.Clones(), "abc")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(root, "deploy-file")
	if err := os.WriteFile(victim, []byte("mine\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(dir, remote.SnapshotComplete)); err != nil {
		t.Fatal(err)
	}
	side.mark(dir, "id1")
	if got, _ := os.ReadFile(victim); string(got) != "mine\n" {
		t.Errorf("the deploy user's file now holds %q", got)
	}
}

// A CopyIn of a directory gives the project user no write on it: the copy is the deploy
// user's tar, not that user's cp, and with write it could swap a directory tar has just
// made for a link to the deploy user's own, where tar would write that user's file. The
// write is needed only for a file's `copy`.
//
// Not parallel: it sets PATH (doorFakes).
func TestDoorCopyInOfADirectoryGivesNoWrite(t *testing.T) {
	acl, _ := doorFakes(t)
	tree := t.TempDir()
	if err := os.Mkdir(filepath.Join(tree, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: t.TempDir()}}
	if _, err := side.CopyIn(filepath.Join(tree, "x"), true); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(acl); strings.Contains(string(got), ":rw") {
		t.Errorf("write given while the deploy user's tar runs in it: %s", got)
	}
}

// A refusal leaves nothing in <space>/work: place copies each mount in turn, and a later
// mount's refusal takes the earlier copies with it, or a project user would fill the disk
// with refused requests.
//
// Not parallel: it sets PATH (doorFakes).
func TestDoorRefusalLeavesNoWork(t *testing.T) {
	doorFakes(t)
	tree := t.TempDir()
	if err := os.Mkdir(filepath.Join(tree, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	space := t.TempDir()
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: space, Tree: tree}}
	argv := append(append([]string{"run", "--rm", "-v", filepath.Join(tree, "x") + ":/src:ro", "-v", "/etc:/dst", remote.UtilImage}, remote.RsyncCopy...), "/src/a/", "/dst/a/")
	if code := side.request("", argv); code == 0 {
		t.Fatal("a bind of /etc taken")
	}
	entries, _ := os.ReadDir(filepath.Join(space, "work"))
	if len(entries) != 0 {
		t.Errorf("left in <space>/work: %v", entries)
	}
}

// A stream ends with its container, as untar does when tar fails (pipeline): with a pipe's
// reader held open in the door until Wait, a container that fails early would never end the
// reader's writer, which blocks past a full pipe, and Wait would wait on it. A restore of a
// corrupt snapshot would hang here.
//
// Not parallel: it sets PATH (doorFakes).
func TestDoorStreamEndsWithItsContainer(t *testing.T) {
	doorFakes(t)
	fail := filepath.Join(t.TempDir(), "docker")
	if err := testfile.Write(fail, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop"}, real: fail}
	done := make(chan int, 1)
	go func() { done <- side.stream(&door.Stream{From: "/f", To: "/o/tar", Docker: []string{"run"}}) }()
	select {
	case code := <-done:
		if code == 0 {
			t.Error("a failed container reads as a success")
		}
	case <-time.After(10 * time.Second):
		t.Error("still waiting 10 s after its container failed")
	}
}

// A caller's arguments to a util script are never code: a util container runs only a
// script in doorKnown, but the caller gives the arguments, and exportTarScript passes them
// to find as "$@", where `-exec` would run anything, as root, with no `--network none`
// asked. The other scripts take one word per place.
func TestDoorScriptArgumentsAreNotCode(t *testing.T) {
	t.Parallel()
	p := door.Policy{Project: "shop", User: "devopsy-shop", Space: "/space", Tree: "/home/devopsy-shop/shop"}
	argv := []string{"run", "--rm", "-v", "shop-prod_db:/x/db", remote.UtilImage, "sh", "-c", exportTarScript, "sh", ".", "-exec", "sh", "-c", "id", ";"}
	if a, err := door.Decide(argv, p, nil, doorTestHost{}, doorKnown()); err == nil {
		t.Errorf("a command of the caller's, as root: %q", a.Docker)
	}
}

// The door takes a command only with the mounts its form pairs it with: devopsy's rsync
// mounts a whole mnt as /src, and its extract one entry as /mnt/<entry>. Paired otherwise,
// a root container could leave a link at the top of the mnt, the deploy user's path a
// bind's source goes by, which is what pinning sources is for: the daemon follows it at
// the next restart (restart: always needs no request), and a race with a util container's
// Real gets a root /dst on the host. rsync with RsyncCopy replaces an empty directory with
// a link to /. A receive from the project user's own daemon on the loopback, which no form
// tells apart, is held to the entry it writes instead (narrow, TestDecideRunNarrowsAnRsync).
func TestDoorPairsCommandsWithTheirMounts(t *testing.T) {
	t.Parallel()
	p := door.Policy{Project: "shop", User: "devopsy-shop", Space: "/space", Tree: "/home/devopsy-shop/shop"}
	mnt := "/space/mnt/shop-prod"
	rsync := append([]string{remote.UtilImage}, remote.RsyncCopy...)
	for what, argv := range map[string][]string{
		"rsync of a link in the release onto an entry": append(append([]string{"run", "-v", p.Tree + "/prod/x:/src:ro", "-v", mnt + ":/dst"}, rsync...), "/src/link", "/dst/"),
		"rsync of a link in an entry onto an entry":    append(append([]string{"run", "-v", mnt + "/data:/src:ro", "-v", mnt + ":/dst"}, rsync...), "/src/link", "/dst/"),
		"a tar's link, the whole mnt mounted":          {"run", "-v", mnt + ":/mnt", "-v", p.Tree + "/prod/t.tar:/in/t.tar:ro", remote.UtilImage, "sh", "-c", emptyAndExtract, "sh", "/in/t.tar", "data", "data"},
	} {
		if a, err := door.Decide(argv, p, nil, doorTestHost{}, doorKnown()); err == nil {
			t.Errorf("%s: %q", what, a.Docker)
		}
	}
}

// The door takes a du of a named volume, which duData and restoreSpace mount at /v
// (mountTarget, duPath): otherwise --snapshot fails for a project user with one ("measuring
// the data (du)"), and a restore's space check says nothing. This test runs duData with a
// named volume against a fake docker and asks the door.
//
// Not parallel: it sets PATH (doorFakes).
func TestDoorTakesDuOfANamedVolume(t *testing.T) {
	_, logged := doorFakes(t)
	d := dataSet{mnt: "/space/mnt/shop-prod", entries: []string{"storage"}, volumes: []cli.Volume{{Key: "db", Name: "shop-prod_db"}}}
	_, _ = duData(context.Background(), newContainer("export", "shop-prod", "1", remote.TaskExport), d)
	out, err := os.ReadFile(logged)
	if err != nil {
		t.Fatal(err)
	}
	argv := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	p := door.Policy{Project: "shop", User: "devopsy-shop", Space: "/space", Tree: "/home/devopsy-shop/shop"}
	if _, err := door.Decide(argv, p, nil, doorTestHost{}, doorKnown()); err != nil {
		t.Errorf("%q: %v", argv, err)
	}
}

// TestDoorTakesWhatDevopsyRuns runs devopsy's own util containers against a fake docker and
// asks the door about each: a form that drifts from its command fails here, not in a
// project user's release. Each run the door decides holds --pull never.
//
// Not parallel: it sets PATH (doorFakes).
func TestDoorTakesWhatDevopsyRuns(t *testing.T) {
	_, logged := doorFakes(t)
	// The probe and the clone make their directory before docker: one this test may write as
	// any user, as CI's is no root.
	space := t.TempDir()
	mnt, dev := space+"/mnt/shop-prod", space+"/mnt/shop-dev"
	clone := space + "/clones/shop/abc/1"
	tree := "/home/devopsy-shop/shop/prod"
	// The caller is this user, as devopsy runs as the project user: its tar gives it its own ids.
	p := door.Policy{Project: "shop", User: "devopsy-shop", UID: strconv.Itoa(os.Getuid()), Space: space, Tree: "/home/devopsy-shop/shop", ProjectUIDs: []uint32{10001, 2000000123, 1900000123}}
	m := uids.Map{Env: 2000000123, Project: 1900000123}
	c := newContainer("export", "shop-prod", "1", remote.TaskExport)
	ctx := context.Background()
	d := dataSet{mnt: mnt, entries: []string{"storage"}, volumes: []cli.Volume{{Key: "db", Name: "shop-prod_db"}}}
	inClone := d.in(clone)
	runs := map[string]func(){
		"du":                 func() { _, _ = duData(ctx, c, d) },
		"du of a clone":      func() { _, _ = duData(ctx, c, inClone) },
		"probe":              func() { reflinks(ctx, c, clone, d) },
		"clone":              func() { _ = cloneData(ctx, c, clone, d) },
		"rsync an entry":     func() { _ = rsyncEntry(ctx, c, mnt, dev, "storage", false) },
		"rsync with owners":  func() { _ = rsyncEntry(ctx, c, mnt, dev, "storage", false, "--chown=10001:10001") },
		"rsync a file":       func() { _ = rsyncEntry(ctx, c, mnt, dev, "app.ini", true) },
		"rsync from a clone": func() { _ = rsyncEntry(ctx, c, inClone.mnt, dev, "storage", false) },
		"rsync a volume":     func() { _ = rsyncVolume(ctx, c, "shop-prod_db:/src/db:ro", "shop-dev_db:/dst/db", "db") },
		"rsync mapped":       func() { _ = rsyncEntry(ctx, c, mnt, dev, "storage", false, m.RsyncArgs()...) },
		"rsync a volume mapped": func() {
			_ = rsyncVolume(ctx, c, "shop-prod_db:/src/db:ro", "shop-dev_db:/dst/db", "db", m.RsyncArgs()...)
		},
		"an extraction into a volume": func() {
			_ = extractEntry(ctx, tree, mnt, tree+"/t.tar", tarEntry{name: "db", forms: []string{"db"}, volume: &cli.Volume{Key: "db", Name: "shop-prod_db"}}, c, "shop-prod", nil, m)
		},
		"a tar": func() {
			_ = tarInto(ctx, c, tree+"/snapshots/1.tmp/data/mnt.storage.tar.zst", []string{"-v", clone + ":/m:ro"}, "mnt", "storage")
		},
		"a share": func() { shareInto(ctx, c, mnt+"/storage", dev+"/storage", "mnt/storage", m) },
		"a volume's root": func() {
			_ = ownVolume(ctx, c, cli.OwnedVolume{Volume: cli.Volume{Key: "db", Name: "shop-prod_db"}, Owner: "10001:10001"})
		},
		"volumes' roots read": func() {
			_, _ = readVolumeRoots(ctx, map[string]cli.OwnedVolume{"db": {Volume: cli.Volume{Key: "db", Name: "shop-prod_db"}, Owner: "10001:10001"}}, c)
		},
	}
	// An entry's extraction maps its owners on Linux, where the door runs: on macOS without
	// a target it maps none (extractEntry).
	if runtime.GOOS != "darwin" {
		runs["an extraction"] = func() {
			_ = extractEntry(ctx, tree, mnt, tree+"/t.tar", tarEntry{name: "storage", forms: []string{"storage"}}, c, "shop-prod", nil, m)
		}
	}
	for name, run := range runs {
		if err := os.Remove(logged); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		run()
		out, err := os.ReadFile(logged)
		if err != nil {
			t.Errorf("%s: docker was not called: %v", name, err)
			continue
		}
		argv := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
		// One script's lines come out of the fake as lines: put them back, by its shape.
		argv = doorJoinScript(argv)
		a, err := door.Decide(argv, p, nil, doorTestHost{}, doorKnown())
		if err != nil {
			t.Errorf("%s: %v\n%q", name, err, argv)
			continue
		}
		// What the door runs for it never has Docker's daemon pull the util image.
		if run := strings.Join(a.Docker, " "); strings.HasPrefix(run, "run ") && !strings.Contains(run, " --pull never ") {
			t.Errorf("%s: the door's run may pull: %s", name, run)
		}
	}
	// A forward's relay, into a container the door made for this user, as its environment's uid.
	const target = "4f1c9e0a7b2d4f1c9e0a7b2d4f1c9e0a7b2d4f1c9e0a7b2d4f1c9e0a7b2d4f1c"
	p.EnvUID = func(name string) (uint32, bool) { return m.Env, name == "shop-prod" }
	daemon := relayDaemon{id: target, labels: map[string]string{door.DoorLabel: p.User, "com.docker.compose.project": "shop-prod", "com.docker.compose.service": "web"}}
	if a, err := door.Decide(forwardRelay(target, m.Env, "shop-prod", 8080).Run(), p, daemon, doorTestHost{}, doorKnown()); err != nil {
		t.Errorf("a forward's relay: %v", err)
	} else if run := strings.Join(a.Docker, " "); !strings.Contains(run, " --pull never ") {
		t.Errorf("a forward's relay: the door's run may pull: %s", run)
	}
	// Its target's run and pid mode, read once, before the relay.
	if _, err := door.Decide(targetInspect(target), p, daemon, doorTestHost{}, doorKnown()); err != nil {
		t.Errorf("a forward's target read: %v", err)
	}
}

// relayDaemon is one container, by its full id.
type relayDaemon struct {
	id     string
	labels map[string]string
}

func (d relayDaemon) Inspect(target string) (string, map[string]string, error) {
	if target != d.id {
		return "", nil, errors.New("no such container")
	}
	return d.id, d.labels, nil
}
func (relayDaemon) Containers() ([]string, error)          { return nil, nil }
func (relayDaemon) Image(string) (string, []string, error) { return "", nil, errors.New("none") }

// doorJoinScript undoes the fake's one word per line for what follows `sh -c`: the word
// after -c runs to the next word the scripts' arguments start with, which is `sh`.
func doorJoinScript(argv []string) []string {
	for i, a := range argv {
		if a != "-c" || i == 0 || argv[i-1] != "sh" {
			continue
		}
		end := len(argv)
		for j := i + 2; j < len(argv); j++ {
			if argv[j] == "sh" {
				end = j
				break
			}
		}
		text := strings.Join(argv[i+1:end], "\n")
		// A clone's ends with a newline the fake's lines lost.
		if strings.HasPrefix(text, "set -e\nmkdir -p /c/mnt") {
			text += "\n"
		}
		return append(append(slices.Clone(argv[:i+1]), text), argv[end:]...)
	}
	return argv
}

// A start runs the image the door read: what a service builds is checked by the door's
// name for it (images.DoorBuild, as the render gives it, whatever image: says), and an
// image still missing refuses, since compose would pull or build one past the check. An
// image's own labels land on its containers past the file's check, so they pass only as one
// the admin lets through (door: labels:), as image metadata, which a base gives every image
// built on it and no build can unset (a builder's stamp like buildah's among it), or as
// compose's own, which it sets again on a container: one the server neither checks nor lets
// through is the admin's to let through, said with its code (door.UncheckedLabel), and
// devopsy's own or a vet's, in any case, is refused for the project alone, as no vet reads an
// image's labels.
func TestDoorChecksWhatAServiceBuilds(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	docker := filepath.Join(bin, "docker")
	if err := testfile.Write(docker, []byte(`#!/bin/sh
case "$*" in
  *" devopsy.internal/shop-prod/labelled") echo '{"Id":"sha256:l","Config":{"Labels":{"devopsy.role":"proxy"}}}' ;;
  *" devopsy.internal/shop-prod/plain") echo '{"Id":"sha256:p","Config":{"Labels":{"a":"b","com.docker.compose.project":"shop-prod"}}}' ;;
  *" devopsy.internal/shop-prod/routed") echo '{"Id":"sha256:r","Config":{"Labels":{"Vetted.Enable":"true"}}}' ;;
  *" devopsy.internal/shop-prod/composed") echo '{"Id":"sha256:c","Config":{"Labels":{"Com.Docker.Compose.x":"1"}}}' ;;
  *" devopsy.internal/shop-prod/unlisted") echo '{"Id":"sha256:u","Config":{"Labels":{"a":"b","ofelia.job-exec.x.command":"id"}}}' ;;
  *" devopsy.internal/shop-prod/described") echo '{"Id":"sha256:d","Config":{"Labels":{"org.opencontainers.image.title":"x","org.label-schema.name":"y","maintainer":"z","io.buildah.version":"1.41.5","Name":"ubi9","cpe":"cpe:/o:x"}}}' ;;
  "image inspect "*) echo "Error: No such image: $5" >&2; exit 1 ;;
  *) exit 1 ;;
esac
`), 0o755); err != nil {
		t.Fatal(err)
	}
	side := &doorSide{policy: door.Policy{Project: "shop", UIDs: []uint32{10001}, Labels: []string{"a"}}, claims: testShopClaims, real: docker}
	file := func(svc string) map[string]any {
		f := map[string]any{"name": "shop-prod", "services": map[string]any{svc: map[string]any{
			"build": map[string]any{"context": "."}, "image": "mongo-express:1", "user": "10001:10001", "security_opt": []any{"no-new-privileges"}}}}
		if errs := door.CheckFile(f, side.policy, "up", side); len(errs) != 0 {
			t.Fatal(errs)
		}
		return f
	}
	unchecked := func(err error) bool {
		var u *door.UncheckedLabel
		return errors.As(err, &u)
	}
	plain := file("plain")
	if err := side.checkImageLabels(plain, "", nil); err != nil {
		t.Errorf("the control: a build with labels let through and compose's is refused: %v", err)
	}
	// Compose gets it by the id checked.
	if got := plain["services"].(map[string]any)["plain"].(map[string]any)["image"]; got != "sha256:p" {
		t.Errorf("a build goes to compose as %v", got)
	}
	// Said as where the label comes from and the way out, since the file has no such label.
	var said bytes.Buffer
	err := side.checkImageLabels(file("labelled"), "", nil)
	report.New(&said, false, 0).Fail(err)
	if want := "devopsy: error: service labelled: its image sets a label this server does not take\n" +
		"devopsy: | image: devopsy.internal/shop-prod/labelled\n" +
		"devopsy: | label: devopsy.role\n" +
		"devopsy: | it comes from the image itself (a LABEL in its Dockerfile, or its base image's), not from the compose file\n" +
		"devopsy: | to fix it:\n" +
		"devopsy: | remove the LABEL and build the image again, or use an image without it\n"; said.String() != want || unchecked(err) {
		t.Errorf("a build labelled devopsy.role (unchecked: %v), said:\n%s\nwant:\n%s", unchecked(err), said.String(), want)
	}
	if err := side.checkImageLabels(file("missing"), "", nil); err == nil || !strings.Contains(err.Error(), "not here") {
		t.Errorf("a build not here yet, which compose would build at the start: %v", err)
	}
	if err := side.checkImageLabels(file("unlisted"), "", nil); err == nil || !unchecked(err) || !slices.Equal(report.Details(err)[1:2], []string{"label: ofelia.job-exec.x.command"}) {
		t.Errorf("a build with a label neither checked nor let through, let through: %v %v", err, report.Details(err))
	}
	if err := side.checkImageLabels(file("described"), "", nil); err != nil {
		t.Errorf("a build carrying image metadata alone: %v", err)
	}
	// Compose's namespace in another case is no admin's to let through either.
	if err := side.checkImageLabels(file("composed"), "", nil); err == nil || unchecked(err) {
		t.Errorf("a build labelled in compose's namespace, in another case: %v", err)
	}
	if err := side.checkImageLabels(file("routed"), "", nil); err == nil || !unchecked(err) {
		t.Errorf("with no vet, a build with a vet's label: %v", err)
	}
	side.policy.Vets = []string{"vetted.*"}
	if err := side.checkImageLabels(file("routed"), "", nil); err == nil || unchecked(err) || !slices.Contains(report.Details(err), "label: Vetted.Enable") {
		t.Errorf("a build with a vet's label, in another case: %v", err)
	}
	if err := side.checkImageLabels(file("plain"), "", nil); err != nil {
		t.Errorf("the control: with a vet, a plain build is refused: %v", err)
	}
}

// A refusal of a label the server neither checks nor lets through, in the file or its
// image, ends with the admin's code for the project user to pass on (report.LabelUnchecked),
// after the refusal it is of; another refusal says none, as only the project can fix it.
// Several refusals of one file are said once, what is refused, each a detail of its own.
func TestDoorSaysTheCodeOfALabelUnchecked(t *testing.T) {
	t.Parallel()
	var said bytes.Buffer
	side := &doorSide{log: report.New(&said, false, 0)}
	if code := side.refusedLabels(errors.New("refused: web: x"), &door.UncheckedLabel{Service: "web", Keys: []string{"x"}}); code != 2 {
		t.Errorf("exit %d", code)
	}
	if want := "devopsy: error: refused: web: x\n" +
		"devopsy: error: W0013: a project's label is one the server neither checks nor lets through\n" +
		"devopsy: | report W0013 to the server's admin\n"; said.String() != want {
		t.Errorf("said:\n%s\nwant:\n%s", said.String(), want)
	}
	said.Reset()
	side.refusedLabels(errors.New("refused: web: privileged"), errors.New("refused: web: privileged"))
	if strings.Contains(said.String(), "W0013") {
		t.Errorf("a refusal of no label:\n%s", said.String())
	}
	// Several refusals of a file: what is refused once, each its own detail.
	said.Reset()
	several := []error{errors.New("refused: web: privileged"), &door.UncheckedLabel{Service: "web", Keys: []string{"x"}}}
	side.refusedLabels(refusals(several), several...)
	if want := "devopsy: error: refused: the server refuses what the compose file asks\n" +
		"devopsy: | web: privileged\n" +
		"devopsy: | web: the label x is one this server neither checks nor lets through\n" +
		"devopsy: error: W0013: a project's label is one the server neither checks nor lets through\n" +
		"devopsy: | report W0013 to the server's admin\n"; said.String() != want {
		t.Errorf("several refusals said:\n%s\nwant:\n%s", said.String(), want)
	}
}

// A start judges the images of what it can start (mayStart): a build under a profile no
// release builds (a release's fetch builds the default services only) is not there, and
// refuses no start that leaves it out; a start that takes its profile, or names it, still
// refuses. Which services are active is compose's own reading, asked only of a file with a
// profile.
func TestDoorStartPassesAProfilesUnbuiltBuild(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	docker := filepath.Join(bin, "docker")
	if err := testfile.Write(docker, []byte(`#!/bin/sh
echo "$*" >>`+calls+`
case "$*" in
  "compose "*"--profile tools config"*) echo '{"services":{"web":{},"tool":{}}}' ;;
  "compose "*" config"*) echo '{"services":{"web":{}}}' ;;
  *" devopsy.internal/shop-prod/web") echo '{"Id":"sha256:w","Config":{"Labels":{}}}' ;;
  "image inspect "*) echo "Error: No such image: $5" >&2; exit 1 ;;
  *) exit 1 ;;
esac
`), 0o755); err != nil {
		t.Fatal(err)
	}
	side := &doorSide{policy: door.Policy{Project: "shop", UIDs: []uint32{10001}, Space: t.TempDir()}, claims: testShopClaims, real: docker}
	build := func(extra map[string]any) map[string]any {
		m := map[string]any{"build": map[string]any{"context": "."}, "user": "10001:10001", "security_opt": []any{"no-new-privileges"}}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	start := func(profiles string, argv ...string) (map[string]any, error) {
		f := map[string]any{"name": "shop-prod", "services": map[string]any{
			"web":  build(nil),
			"tool": build(map[string]any{"profiles": []any{"tools"}}),
		}}
		if errs := door.CheckFile(f, side.policy, argv[0], side); len(errs) != 0 {
			t.Fatal(errs)
		}
		may, err := side.mayStart(f, profiles, bin, argv)
		if err != nil {
			return f, err
		}
		return f, side.checkImageLabels(f, "", may)
	}
	f, err := start("", "up", "-d")
	if err != nil {
		t.Errorf("a start without the tools profile is refused for its unbuilt build: %v", err)
	}
	if got := f["services"].(map[string]any)["web"].(map[string]any)["image"]; got != "sha256:w" {
		t.Errorf("the control: web goes to compose as %v", got)
	}
	if _, err := start("tools", "up", "-d"); err == nil || !strings.Contains(err.Error(), "tool: its image devopsy.internal/shop-prod/tool is not here") {
		t.Errorf("a start with the tools profile, its build missing: %v", err)
	}
	if _, err := start("", "run", "--rm", "tool"); err == nil || !strings.Contains(err.Error(), "not here") {
		t.Errorf("a run naming the profile's service, its build missing: %v", err)
	}
	// A file with no profile asks compose nothing.
	before := readString(calls)
	plain := map[string]any{"name": "shop-prod", "services": map[string]any{"web": build(nil)}}
	if may, err := side.mayStart(plain, "", bin, []string{"up"}); may != nil || err != nil || readString(calls) != before {
		t.Errorf("a file with no profile: %v, %v, compose asked: %v", may, err, readString(calls) != before)
	}
}

// A project's build runs on a BuildKit of its own, made at its first build, on a network of
// its own and restarted by nothing: on one builder, a cache mount is shared across projects by
// its id, on Docker's default bridge, which every container shares, one project's build step
// reaches another's builder and what its build listens on, and one Docker restarts comes back
// after a reboot with no build to stop it. A builder made otherwise (on that bridge, restarted
// by Docker, its container's own policy, never buildx's words, or with no resolver named for its
// steps) is made again, under its lock exclusive: beside a running build of another environment
// the remake waits, says so and removes nothing, and a wait that sees another build make it
// again ends there. One never booted (no container) is judged by its record alone. A container and cache of its name left
// with no builder go before one is made anew. Its settings stay the door's.
func TestDoorBuildsOnTheProjectsBuilder(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	log := filepath.Join(dir, "docker.log")
	made, policy := filepath.Join(dir, "made"), filepath.Join(dir, "policy")
	docker := filepath.Join(dir, "docker")
	if err := testfile.Write(docker, []byte(`#!/bin/sh
echo "$BUILDX_CONFIG $*" >>`+log+`
case "$*" in
  "buildx inspect "*) [ -e `+made+` ] && cat `+made+` ;;
  'container inspect --format {{range .NetworkSettings.Networks}}{{.NetworkID}} {{end}} buildx_buildkit_devopsy-shop0') [ -e `+policy+` ] && echo netid ;;
  'network ls -q --no-trunc --filter name=^devopsy-shop-build$') if [ -e `+dir+`/net ]; then echo netid; fi ;;
  "container inspect --format "*) [ -e `+policy+` ] && cat `+policy+` ;;
  "buildx create "*) echo "Driver Options: network=\"${8#network=}\" restart-policy=\"${10#restart-policy=}\"" >`+made+`; rm -f `+policy+`
    mkdir -p "$BUILDX_CONFIG/instances" && printf '{"Nodes":[{"Files":{"buildkitd.toml":"%s"}}]}' "$(base64 <"${12}" | tr -d '\n')" >"$BUILDX_CONFIG/instances/devopsy-shop" ;;
  "buildx rm "*) rm -f `+made+` `+policy+` `+dir+`/state "$BUILDX_CONFIG/instances/devopsy-shop" ;;
  "volume inspect "*) [ -e `+dir+`/state ] ;;
  "rm -f "*) rm -f `+policy+` ;;
  "volume rm "*) rm -f `+dir+`/state ;;
  "network inspect "*) [ -e `+dir+`/net ] ;;
  "network create "*) touch `+dir+`/net ;;
esac
`), 0o755); err != nil {
		t.Fatal(err)
	}
	space := filepath.Join(dir, "space", "buildx")
	timing := builderTiming{lock: 300 * time.Millisecond}
	// build is a request's build, its own door process.
	build := func() (string, error) {
		t.Helper()
		os.Remove(log)
		side := &doorSide{policy: door.Policy{Project: "shop", Space: filepath.Join(dir, "space")}, real: docker, timing: timing}
		env, err := side.builder()
		if err != nil {
			return readString(log), err
		}
		if !slices.Contains(env, "BUILDX_BUILDER=devopsy-shop") || !slices.Contains(env, "BUILDX_CONFIG="+space) {
			t.Errorf("a build's environment: %q", env)
		}
		// One request reads it once, for every claim and build it makes.
		got := readString(log)
		if again, err := side.builder(); err != nil || !slices.Equal(again, env) || readString(log) != got {
			t.Errorf("the builder read again in one request (%v):\n%s", err, readString(log))
		}
		// The config's file is a temporary one, gone once buildx copied it.
		config := regexp.MustCompile(`(--buildkitd-config) (\S+)`)
		for _, m := range config.FindAllStringSubmatch(got, -1) {
			if _, err := os.Stat(m[2]); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the builder's config is left behind: %v", err)
			}
		}
		return config.ReplaceAllString(got, "$1 F"), nil
	}
	container := space + " container inspect --format {{.HostConfig.RestartPolicy.Name}} buildx_buildkit_devopsy-shop0\n"
	// Its boot's look (builderBootable), once its record is right: the network's id, and the
	// container's when it has one.
	cnets := space + " container inspect --format {{range .NetworkSettings.Networks}}{{.NetworkID}} {{end}} buildx_buildkit_devopsy-shop0\n"
	nls := space + " network ls -q --no-trunc --filter name=^devopsy-shop-build$\n"
	boot := nls + cnets
	inspect := space + " buildx inspect devopsy-shop\n" + container
	// A look for a container and cache of its name left with no builder: none.
	leftover := container + space + " volume inspect buildx_buildkit_devopsy-shop0_state\n"
	create := space + " buildx create --name devopsy-shop --driver docker-container --driver-opt network=devopsy-shop-build --driver-opt restart-policy=no --buildkitd-config F\n"
	if got, err := build(); err != nil || got != leftover+create+boot+space+" network create devopsy-shop-build\n" {
		t.Errorf("the first build (%v) asked:\n%s", err, got)
	}
	// What a claim runs too (builder): no lock taken, no stopper started, the builder booted by
	// nothing it asks.
	if _, err := os.Stat(door.BuildersLocksOf(filepath.Join(dir, "space"))); !errors.Is(err, os.ErrNotExist) || strings.Contains(readString(log), "bootstrap") {
		t.Errorf("a claim's builder took a lock or booted it: %v", err)
	}
	// Made, never booted, then booted as devopsy makes it: its network looked at each time, as
	// a prune takes it from a builder stopped between builds.
	if got, err := build(); err != nil || got != inspect+boot {
		t.Errorf("a build on the builder made (%v) asked:\n%s", err, got)
	}
	write(t, policy, "no\n", 0o644)
	if got, err := build(); err != nil || got != inspect+boot {
		t.Errorf("a build on the builder booted (%v) asked:\n%s", err, got)
	}
	// Made otherwise: on the default bridge, before builders had networks of their own; then
	// one Docker restarts, booted with no policy of devopsy's.
	// Inspected before, as the lock's wait begins, and again under it: another build may end
	// its remake between the last two.
	remade := inspect + inspect + inspect + space + " buildx rm devopsy-shop\n" + leftover + create + boot
	for name, c := range map[string][2]string{"on the default bridge": {"Driver Options: \n", "no\n"}, "restarted by Docker": {"Driver Options: network=\"devopsy-shop-build\"\n", "unless-stopped\n"}} {
		write(t, made, c[0], 0o644)
		write(t, policy, c[1], 0o644)
		if got, err := build(); err != nil || got != remade {
			t.Errorf("a builder %s (%v), asked:\n%s", name, err, got)
		}
	}
	// Made before devopsy named its steps' resolver.
	write(t, filepath.Join(space, "instances", "devopsy-shop"), `{"Nodes":[{"DriverOpts":{"network":"devopsy-shop-build"}}]}`, 0o644)
	write(t, policy, "no\n", 0o644)
	if got, err := build(); err != nil || got != remade {
		t.Errorf("a builder whose steps ask Google's resolver (%v), asked:\n%s", err, got)
	}
	// A container and cache left with no builder (a boot racing a key's removal) go before a
	// builder is made anew, which would take them, a removed key's cache with them: under its
	// lock exclusive, looked at again under it, where no build boots it.
	os.Remove(made)
	os.Remove(filepath.Join(space, "instances", "devopsy-shop"))
	write(t, policy, "no\n", 0o644)
	write(t, filepath.Join(dir, "state"), "", 0o644)
	want := container + container + space + " rm -f buildx_buildkit_devopsy-shop0\n" +
		space + " volume inspect buildx_buildkit_devopsy-shop0_state\n" + space + " volume rm buildx_buildkit_devopsy-shop0_state\n" + create + boot
	if got, err := build(); err != nil || got != want {
		t.Errorf("a builder made beside a leftover container (%v), asked:\n%s", err, got)
	}
	// Beside a running build, the remake waits, then gives up, removing nothing.
	lock := door.BuilderLockOf(filepath.Join(dir, "space"), "shop")
	running, err := pathlock.Take(lock, "", syscall.LOCK_SH, nil)
	if err != nil {
		t.Fatal(err)
	}
	write(t, policy, "unless-stopped\n", 0o644)
	if got, err := build(); err == nil || !strings.Contains(err.Error(), "shop's builder is not as devopsy makes it, and stays") || strings.Contains(got, "buildx rm") {
		t.Errorf("a remake beside a running build (%v), asked:\n%s", err, got)
	}
	// Another build makes it again meanwhile: the wait ends there, with no remake of its own.
	go func() {
		time.Sleep(100 * time.Millisecond)
		os.WriteFile(policy, []byte("no\n"), 0o644)
	}()
	if got, err := build(); err != nil || strings.Contains(got, "buildx rm") {
		t.Errorf("a remake another build did meanwhile (%v), asked:\n%s", err, got)
	}
	running.Close()
}

// builderRecordRight is buildx's record of a builder of shop's as devopsy makes it, its config "[dns]".
const builderRecordRight = `{"Name":"devopsy-shop","Driver":"docker-container","Nodes":[{"Files":{"buildkitd.toml":"W2Ruc10K"}}]}`

// A builder's config names Docker's resolver for its RUN steps, which BuildKit would otherwise
// replace with Google's, and keeps what the admin set for every builder, its own resolver too.
func TestBuilderConfigNamesTheResolver(t *testing.T) {
	t.Parallel()
	const own = "\n[dns]\nnameservers = [\"127.0.0.11\"]\n"
	mirror := "[registry.\"mirror.example.com\"]\n  http = true"
	for name, c := range map[string]struct{ admin, want string }{
		"no config of the admin's":     {"", own},
		"a mirror":                     {mirror, mirror + own},
		"a resolver":                   {mirror + "\n[dns]\n  nameservers = [\"192.0.2.53\"]\n", mirror + "\n[dns]\n  nameservers = [\"192.0.2.53\"]\n"},
		"a resolver as a dotted key":   {"dns.nameservers = [\"192.0.2.53\"]\n", "dns.nameservers = [\"192.0.2.53\"]\n"},
		"a resolver commented out":     {"# [dns]\n", "# [dns]\n" + own},
		"a registry with dns its name": {"[registry.\"dns\"]\n", "[registry.\"dns\"]\n" + own},
	} {
		space := t.TempDir()
		if c.admin != "" {
			write(t, filepath.Join(door.BuildxConfigOf(space), "buildkitd.default.toml"), c.admin, 0o644)
		}
		if got, err := builderConfig(space); err != nil || string(got) != c.want {
			t.Errorf("%s: %v\n%s\nwant:\n%s", name, err, got, c.want)
		}
	}
}

// The builders' config is told as leaving RUN steps with no DNS only where it sets a network mode
// of BuildKit's own and no resolver.
func TestBuildersNoDNS(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ admin, want string }{
		"no config":                 {"", ""},
		"a mirror":                  {"[registry.\"mirror.example.com\"]\n  http = true\n", ""},
		"bridge":                    {"[worker.oci]\n  networkMode = \"bridge\"\n", "bridge"},
		"cni":                       {"[worker.oci]\n  networkMode = 'cni'\n", "cni"},
		"bridge as a dotted key":    {"worker.oci.networkMode = \"bridge\"\n", "bridge"},
		"bridge and a resolver":     {"[worker.oci]\n  networkMode = \"bridge\"\n[dns]\n  nameservers = [\"192.0.2.53\"]\n", ""},
		"bridge commented out":      {"[worker.oci]\n  # networkMode = \"bridge\"\n", ""},
		"bridge, dns commented out": {"[worker.oci]\n  networkMode = \"bridge\"\n# [dns]\n", "bridge"},
		"the host's network":        {"[worker.oci]\n  networkMode = \"host\"\n", ""},
	} {
		space := t.TempDir()
		if c.admin != "" {
			write(t, buildersConfigOf(space), c.admin, 0o644)
		}
		if got := buildersNoDNS(space); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// A builder whose inspect fails is not a builder gone: its container and its cache stay.
func TestDoorKeepsABuildersCacheWhenItsInspectFails(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	log := filepath.Join(dir, "docker.log")
	failed := filepath.Join(dir, "failed")
	space := filepath.Join(dir, "space")
	// The builder is there by everything but the first inspect: buildx's record of it, its
	// listing, its container (running, as devopsy makes it) and its state volume.
	write(t, filepath.Join(door.BuildxConfigOf(space), "instances", "devopsy-shop"), builderRecordRight, 0o644)
	docker := filepath.Join(dir, "docker")
	write(t, docker, `#!/bin/sh
echo "$*" >>`+log+`
case "$*" in
  "buildx inspect "*)
    [ -e `+failed+` ] || { : >`+failed+`; echo 'signal: killed' >&2; exit 137; }
    echo 'Driver Options: network="devopsy-shop-build" restart-policy="no"' ;;
  "container inspect --format "*) echo no ;;
  "buildx create "*) echo 'ERROR: existing instance for "devopsy-shop" but no append mode' >&2; exit 1 ;;
  "volume inspect "*|"network inspect "*) ;;
esac
`, 0o755)
	side := &doorSide{policy: door.Policy{Project: "shop", Space: space}, real: docker, timing: builderTiming{lock: 300 * time.Millisecond}}
	_, err := side.builder()
	for _, removal := range []string{"rm -f buildx_buildkit_devopsy-shop0", "volume rm buildx_buildkit_devopsy-shop0_state", "buildx rm "} {
		if strings.Contains(readString(log), removal) {
			t.Errorf("an inspect that failed beside a builder that is there (%v) ran %q:\n%s", err, removal, readString(log))
		}
	}
}

// Two first builds at once both pass, the second leaving the builder the first made and booted
// as it is: a container of its name goes only under the builder's lock exclusive, looked at
// again under it, which the first build's boot holds shared.
func TestDoorFirstBuildsAtOnceKeepTheBuilder(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	log := filepath.Join(dir, "docker.log")
	looked := filepath.Join(dir, "looked")
	space := filepath.Join(dir, "space")
	// No builder at this build's first look, by buildx's record or its inspect; by its next
	// look, at a container of its name, the other build made it and booted it.
	record := filepath.Join(door.BuildxConfigOf(space), "instances", "devopsy-shop")
	docker := filepath.Join(dir, "docker")
	write(t, docker, `#!/bin/sh
echo "$*" >>`+log+`
case "$*" in
  "buildx inspect "*)
    [ -e `+looked+` ] || { : >`+looked+`; echo 'ERROR: no builder "devopsy-shop" found' >&2; exit 1; }
    echo 'Driver Options: network="devopsy-shop-build" restart-policy="no"' ;;
  'container inspect --format {{range .NetworkSettings.Networks}}{{.NetworkID}} {{end}} buildx_buildkit_devopsy-shop0') echo netid ;;
  'network ls -q --no-trunc --filter name=^devopsy-shop-build$') echo netid ;;
  "container inspect --format "*) mkdir -p "$(dirname `+record+`)"; echo '`+builderRecordRight+`' >`+record+`; : >`+looked+`; echo no ;;
  "buildx create "*) echo 'ERROR: existing instance for "devopsy-shop" but no append mode' >&2; exit 1 ;;
  "volume inspect "*|"network inspect "*) ;;
esac
`, 0o755)
	side := &doorSide{policy: door.Policy{Project: "shop", Space: space}, real: docker, timing: builderTiming{lock: 300 * time.Millisecond}}
	if _, err := side.builder(); err != nil {
		t.Fatalf("the second first build: %v", err)
	}
	for _, removal := range []string{"rm -f buildx_buildkit_devopsy-shop0", "volume rm buildx_buildkit_devopsy-shop0_state"} {
		if strings.Contains(readString(log), removal) {
			t.Errorf("a first build beside another that made and booted the builder ran %q:\n%s", removal, readString(log))
		}
	}
}

// A builder whose network a prune took boots once its network is back: Docker keeps, in a
// stopped container, the id of each network it was on, never the name alone, so a network made
// again under the same name is another to it, and its start fails on the old id.
//
// The fake keeps the network's id in the container as Docker does.
func TestDoorBuilderBootsOnItsNetworkMadeAgain(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	log := filepath.Join(dir, "docker.log")
	space := filepath.Join(dir, "space")
	// net holds the network's id while it is there; attached the id the builder's container
	// (booted once, stopped, policy no) was made on.
	net, attached := filepath.Join(dir, "net"), filepath.Join(dir, "attached")
	write(t, attached, "old\n", 0o644)
	record := filepath.Join(door.BuildxConfigOf(space), "instances", "devopsy-shop")
	write(t, record, builderRecordRight, 0o644)
	docker := filepath.Join(dir, "docker")
	write(t, docker, `#!/bin/sh
echo "$*" >>`+log+`
case "$*" in
  "buildx inspect devopsy-shop") [ -e `+record+` ] && echo 'Driver Options: network="devopsy-shop-build" restart-policy="no"' ;;
  "buildx create "*) mkdir -p "$BUILDX_CONFIG/instances" && echo '`+builderRecordRight+`' >`+record+` ;;
  "buildx rm devopsy-shop") rm -f `+record+` `+attached+` ;;
  'container inspect --format {{range .NetworkSettings.Networks}}{{.NetworkID}} {{end}} buildx_buildkit_devopsy-shop0') [ -e `+attached+` ] && cat `+attached+` ;;
  'network ls -q --no-trunc --filter name=^devopsy-shop-build$') if [ -e `+net+` ]; then cat `+net+`; fi ;;
  "container inspect --format "*) [ -e `+attached+` ] && echo no ;;
  "rm -f buildx_buildkit_devopsy-shop0"|"rm buildx_buildkit_devopsy-shop0") rm -f `+attached+` ;;
  "network inspect devopsy-shop-build") [ -e `+net+` ] ;;
  "network create devopsy-shop-build") echo new >`+net+` ;;
  "network disconnect "*) : ;;
  "network connect devopsy-shop-build buildx_buildkit_devopsy-shop0") cp `+net+` `+attached+` ;;
  "volume "*) : ;;
  *) exit 9 ;;
esac
`, 0o755)
	side := &doorSide{policy: door.Policy{Project: "shop", Space: space}, real: docker, timing: builderTiming{lock: 300 * time.Millisecond}}
	if _, err := side.builder(); err != nil {
		t.Fatalf("a build on a builder whose network is gone: %v", err)
	}
	// The boot: buildx makes a container that is not there on the network as named; one that
	// is there starts only on the network whose id it keeps.
	if on, err := os.ReadFile(attached); err == nil && string(on) != readString(net) {
		t.Errorf("the builder's container is left on the network a prune took (%q, the network now %q), so its boot fails; docker was asked:\n%s", strings.TrimSpace(string(on)), strings.TrimSpace(readString(net)), readString(log))
	}
}

// A remake that removed the builder and could not make it again says the builder could not be
// made, never that it stays.
//
// The fake's builder is made otherwise (on the default bridge), its removal works and its
// create fails.
func TestDoorSaysABuilderRemovedAndNotMadeAgainIsGone(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	log := filepath.Join(dir, "docker.log")
	space := filepath.Join(dir, "space")
	record := filepath.Join(door.BuildxConfigOf(space), "instances", "devopsy-shop")
	write(t, record, builderRecordRight, 0o644)
	docker := filepath.Join(dir, "docker")
	write(t, docker, `#!/bin/sh
echo "$*" >>`+log+`
case "$*" in
  "buildx inspect devopsy-shop") [ -e `+record+` ] && echo 'Driver Options: ' ;;
  "buildx rm devopsy-shop") rm -f `+record+` ;;
  "buildx create "*) echo 'ERROR: could not create a builder instance' >&2; exit 1 ;;
  "container inspect "*|"volume inspect "*) exit 1 ;;
  'network ls -q --no-trunc --filter name=^devopsy-shop-build$') echo netid ;;
  *) exit 9 ;;
esac
`, 0o755)
	side := &doorSide{policy: door.Policy{Project: "shop", Space: space}, real: docker, timing: builderTiming{lock: 300 * time.Millisecond}}
	_, err := side.builder()
	if err == nil {
		t.Fatalf("a builder removed and not made again passed; docker was asked:\n%s", readString(log))
	}
	if _, serr := os.Stat(record); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("the fake's builder was not removed (%v); docker was asked:\n%s", serr, readString(log))
	}
	if strings.Contains(err.Error(), "stays") || !strings.Contains(err.Error(), "could not be made") {
		t.Errorf("a builder removed and not made again is said to stay: %v", err)
	}
}

// A root copy's modes narrow what the project user may write in an entry it wrote (an ACL's
// mask), so the door gives it back there, as root, where it was lost; with no entry, nothing.
func TestDoorRegrantsWhatACopyWrote(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	log := filepath.Join(dir, "docker.log")
	docker := filepath.Join(dir, "docker")
	// The util image is there, built today.
	fake := "#!/bin/sh\ncase \"$*\" in \"image inspect \"*) echo \"sha256:util $(date -u +%Y-%m-%dT%H:%M:%SZ)\"; exit ;; esac\necho \"$*\" >>" + log + "\n"
	if err := testfile.Write(docker, []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", UID: "10002", Space: filepath.Join(dir, "space")}, real: docker}
	if err := side.regrant(nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(log); err == nil {
		t.Error("a grant with no entry")
	}
	data, ini := filepath.Join(side.policy.Mnt("shop-prod"), "data"), filepath.Join(side.policy.Mnt("shop-prod"), "app.ini")
	if err := side.regrant([]string{data, ini}); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(log)
	want := "run --rm --network none --pull never --cap-drop MKNOD --security-opt no-new-privileges --read-only --tmpfs /tmp:rw,noexec,nosuid,nodev,size=1m -v " + data + ":/e/0 -v " + ini + ":/e/1 " + remote.UtilImage +
		" find /e/0 /e/1 -xdev ( -type d -o -type f ) ! -perm -g=w -exec setfacl -m u:10002:rwX {} +\n"
	if string(got) != want {
		t.Errorf("docker was asked:\n%s\nwant:\n%s", got, want)
	}
	// A detached copy's entries are read from its mounts when it is removed (Removes): what
	// it wrote in an entry, never a whole mnt, the deploy user's, nor a path elsewhere.
	mounts := filepath.Join(dir, "mounts")
	if err := testfile.Write(mounts, []byte("#!/bin/sh\n[ \"$1 $6\" = 'inspect daemon' ] || exit 1\nprintf '%s\\n' "+data+" "+filepath.Dir(data)+" /etc\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	side.real = mounts
	if got := side.writtenEntries([]string{"daemon", "gone"}); !slices.Equal(got, []string{data}) {
		t.Errorf("a removed container's written entries: %q, want %q", got, data)
	}
}

// The door's space on a mount that takes setuid files and devices lets a container's setuid
// file cross projects and a crafted tar reach root, so the door does nothing there, and tells
// the project user only a code to pass on to the admin. A test's temporary directory is on no
// such mount, mostly.
func TestDoorRefusesASpaceWithSetuid(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if nosuid, nodev, _ := mountGuards(dir); nosuid && nodev {
		t.Skip("this machine's temporary directories are on such a mount")
	}
	err := spaceGuarded(dir)
	if err == nil || !strings.Contains(err.Error(), "nosuid and nodev") {
		t.Errorf("a space on a plain mount: %v", err)
	}
	if err := spaceGuarded(filepath.Join(t.TempDir(), "none")); err == nil {
		t.Error("a space that is not there")
	}
	// The project user asking can only pass it on: the code for the server's admin and no way
	// out, the refusals' log keeping what is wrong.
	var b strings.Builder
	if err := refuseUnguarded(report.New(&b, false, 0), dir); err == nil || !strings.Contains(err.Error(), dir) ||
		b.String() != "devopsy: error: W0002: the project users' directory is not on a mount with nosuid and nodev\ndevopsy: | report W0002 to the server's admin\n" {
		t.Errorf("the door's refusal (%v):\n%s", err, b.String())
	}
}

// The door does nothing while the project users' firewall is not loaded, by its last load's
// mark: none (a load that failed, at boot too) or another kind's (the containers' alone). The
// project user is told W0001 for the admin and no way out.
func TestDoorRefusesAnUnloadedFirewall(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mark := filepath.Join(dir, "loaded")
	refused := func() (string, error) {
		var b strings.Builder
		err := refuseUnloaded(report.New(&b, false, 0), mark)
		return b.String(), err
	}
	if said, err := refused(); err == nil || said != "devopsy: error: W0001: the server's firewall is not loaded as devopsy loads it\ndevopsy: | report W0001 to the server's admin\n" {
		t.Errorf("no mark (%v):\n%s", err, said)
	}
	write(t, mark, remote.FirewallContainers+"\n", 0o644)
	if _, err := refused(); err == nil {
		t.Error("the containers' firewall alone")
	}
	write(t, mark, remote.FirewallDoor+"\n", 0o644)
	if said, err := refused(); err != nil || said != "" {
		t.Errorf("the door's (%v):\n%s", err, said)
	}
}

// sshd lets a project user in by what --authorized-keys prints: only lines that are keys, none
// for a user with no keys, and nothing at all for a name that is no project user's.
func TestAuthorizedKeysPrintsOnlyKeys(t *testing.T) {
	t.Parallel()
	const key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEuaxIKUCdcH/5b0njntAmDSby4e2SdCbfB+x/kDNl8g op@laptop"
	file := filepath.Join(t.TempDir(), "devopsy-shop")
	write(t, file, "# a comment\nnot a key at all\n"+key+"\n", 0o600)
	var out strings.Builder
	if code := printAuthorizedKeys(&out, file); code != 0 || out.String() != key+"\n" {
		t.Errorf("printed (%d) %q", code, out.String())
	}
	out.Reset()
	if code := printAuthorizedKeys(&out, file+"-none"); code != 0 || out.Len() != 0 {
		t.Errorf("no keys (%d) %q", code, out.String())
	}
	for _, args := range [][]string{nil, {"root"}, {"devopsy-"}, {"devopsy-Shop"}, {"devopsy-shop", "x"}, {"devopsy-../x"}} {
		if code := runAuthorizedKeys(args); code == 0 {
			t.Errorf("%q: answered", args)
		}
	}
}

// Compose names are flat, so a project whose name extends another's, or that another's
// extends, would share names with it: whichever came first holds the other's networks,
// volumes and containers. The same name is the project itself, as a release root's project
// moving to its own user is.
func TestProjectNameClash(t *testing.T) {
	t.Parallel()
	others := []string{"shop", "blog-admin", "traefik"}
	// devopsy's own names are under devopsy-: the util image's old names (devopsy-util, root with host
	// mounts, which a project named devopsy could build and remove), the project users, the
	// group, the builders. Nor is a project whose user would bear a group of devopsy's name
	// (devopsy-projects, devopsy-door): useradd gives a user a group of its own name.
	for project, clash := range map[string]bool{
		"shop": false, "shopadmin": false, "admin-shop": false, "blog": true, "shop-admin": true, "traefik-x": true, "blog-admin": false, "blog-admin-eu": true, "devopsy": true, "devopsy-util": true,
		"projects": true, "door": true,
	} {
		if f := projectNameClash(project, others, "/srv", func(string) bool { return false }); (f != nil) != clash {
			t.Errorf("%s: %+v", project, f)
		}
	}
	// Each refusal says which rule, and its fix is that rule's: a reserved name is renamed, a
	// clash names the other project, with an example of the name both have, and the leftover
	// of a project gone only beside a clash, and only when that project is not live.
	for project, want := range map[string][]string{
		"door":       {"door is one of devopsy's own names: its user, devopsy-door, would be one of devopsy's groups", "give the project another name"},
		"devopsy-x":  {"devopsy-x is under devopsy's own names", "give the project another name"},
		"shop-admin": {"shop-admin would share compose names with shop: shop-admin-prod would also be shop's environment admin-prod", "a name that does not start with shop-", "if shop is gone from this server, its directory in /srv still holds its name"},
		"blog":       {"blog would share compose names with blog-admin: blog-admin-prod would also be blog's environment admin-prod", "a name that no other project's starts with followed by a dash"},
	} {
		f := projectNameClash(project, others, "/srv", func(string) bool { return false })
		if f == nil {
			t.Fatalf("%s let through", project)
		}
		text := f.Msg
		for _, r := range f.Remedies {
			text += "\n" + r.Text
		}
		for _, w := range want {
			if !strings.Contains(text, w) {
				t.Errorf("%s: no %q in:\n%s", project, w, text)
			}
		}
		if (project == "door" || project == "devopsy-x") && strings.Contains(text, "gone") {
			t.Errorf("%s: a leftover's fix for a reserved name:\n%s", project, text)
		}
	}
	if f := projectNameClash("shop-admin", others, "/srv", func(p string) bool { return p == "shop" }); f == nil || len(f.Remedies) != 1 || strings.Contains(f.Remedies[0].Text, "gone") {
		t.Errorf("a clash with a live project offers its leftover's fix: %+v", f)
	}
}

// A project the deploy user releases is refused when it shares compose names with a project
// user's, either extending the other's name, as --project-users add refuses that user beside
// it: a name of its own could be one the user runs as an instance's. Its own name is the
// project user's to release, which the names' check refuses on its own.
func TestDoorProjectClash(t *testing.T) {
	t.Parallel()
	d := &remote.Door{Users: map[string]remote.DoorUser{"devopsy-shop": {Project: "shop"}, "devopsy-blog-admin": {Project: "blog-admin"}}}
	for project, want := range map[string]string{
		"shop-eu":       "devopsy-shop",
		"blog":          "devopsy-blog-admin",
		"shop":          "",
		"shopadmin":     "",
		"blog-admin":    "",
		"traefik":       "",
		"blog-admin-eu": "devopsy-blog-admin",
	} {
		if who, why := doorProjectClash(d, project); who != want || (who != "") != (why != "") {
			t.Errorf("%s: %q, %q, want %q", project, who, why, want)
		}
	}
	if who, _ := doorProjectClash(nil, "shop-eu"); who != "" {
		t.Errorf("no door: %q", who)
	}
}

// No compose command runs while a container the door did not make for this user is under the
// project's names, the deploy user's or another project user's: compose acts on whatever its
// project's label finds, and such a container runs as root with any mount. Its fix takes down
// every project it names.
func TestDoorRefusesWhatItDidNotMake(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	rows := filepath.Join(dir, "rows")
	docker := filepath.Join(dir, "docker")
	if err := testfile.Write(docker, []byte("#!/bin/sh\n[ \"$1 $2\" = 'ps -a' ] || exit 1\ncat "+rows+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Others: []string{"shop-two"}}, real: docker}
	mine := `["aaa","shop-prod","","devopsy-shop","aaa-1"]` + "\n" + `["bbb","","shop-dev","devopsy-shop","bbb-1"]` + "\n" +
		`["ccc","other-prod","","","ccc-1"]` + "\n" + `["ddd","shop-two-prod","","","ddd-1"]` + "\n"
	for _, c := range []struct {
		name, rows, want string
	}{
		{"the door's own, and others' under other names", mine, ""},
		{"the deploy user's", mine + `["eee","shop-prod","","","eee-1"]` + "\n", "shop-prod"},
		{"another project user's", mine + `["fff","","shop-stage","devopsy-other","fff-1"]` + "\n", "shop-stage"},
		{"a label with spaces", mine + `["ggg","shop-prod","","devopsy-shop x","ggg-1"]` + "\n", "shop-prod"},
	} {
		if err := testfile.Write(rows, []byte(c.rows), 0o644); err != nil {
			t.Fatal(err)
		}
		err := side.foreign()
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: %v, want it named", c.name, err)
		}
	}
	// Under two projects, its fix takes both down.
	if err := testfile.Write(rows, []byte(mine+`["eee","shop-prod","","","eee-1"]`+"\n"+`["fff","shop-stage","","","fff-1"]`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var f *report.Failure
	if err := side.foreign(); !errors.As(err, &f) || len(f.Remedies) != 1 || !slices.Equal(f.Remedies[0].Cmds, []string{"docker compose -p shop-prod down", "docker compose -p shop-stage down"}) {
		t.Errorf("two projects under its names: %+v", err)
	}
	if err := (&doorSide{policy: side.policy, real: "/nonexistent"}).foreign(); err == nil {
		t.Error("with no answer from Docker: not refused")
	}
}

// doorImageFake is a docker for the door's image checks: its store is dir/store, one
// image a line, `<ref>|<id>|<digests>|<tags>|<labels json>` (digests and tags separated
// by spaces, a ref with no line not here, so a name and the digest it holds are separate
// lines, which a test moves apart); its registry dir/registry, `<ref>|<digest>` a line,
// what a pull of the ref gets, printed as docker pull prints it (`Digest: ...`), and what
// buildx imagetools inspect answers (dir/slowread's refs never, dir/unreachable's with Go's words
// for a request that got no answer, as a copy of one does, one with a file in dir/answers, by
// its ref with / : @ as _, failing with what it says, as a copy of one does, one it does not
// know buildx's not found); a pull of a ref listed in dir/fails fails. A claim's copy
// (imagetools create) is the layout fakeManifest wrote for the ref (spoilCopy spoils one), one
// listed in dir/uncopied refused with buildx's words for a blob's 403, one it has none of with
// buildx's for a blob not found, and
// its load puts the image in the store (see the cases). It logs
// every call in dir/calls, and answers compose with its arguments
// and the file it was given, for a door that execs it (doorComposeHelper). Image
// inspects answer the two formats the door uses today and `{{json .}}`, as
// images.CLI.Inspect reads it, and a listing of images says dir/names. Its containers are dir/containers, one a line,
// `<id>|<labels json>|<mounts json>`, which a listing by label filters gives whatever its
// filters (whose each one is, its inspect says) and a container's inspect answers, unless
// dir/inspectfails is there; a listing of every container gives none.
func doorImageFake(t *testing.T, dir string) string {
	t.Helper()
	in := func(name string) string { return filepath.Join(dir, name) }
	docker := in("docker")
	write(t, docker, `#!/bin/sh
all="$*"
echo "$all" >>`+in("calls")+`
for a; do ref=$a; done
# Docker resolves repo:tag@digest by the digest alone, as repo@digest.
entry() {
  r=$1; case $r in *@*) n=${r%@*}; case ${n##*/} in *:*) r=${n%:*}@${r#*@} ;; esac ;; esac
  awk -F'|' -v r="$1" -v s="$r" '$1==r || $1==s' `+in("store")+` 2>/dev/null | head -1
}
field() { printf '%s\n' "$1" | cut -d'|' -f"$2"; }
tojson() { printf '['; first=1; for x in $1; do [ $first = 1 ] || printf ','; printf '"%s"' "$x"; first=0; done; printf ']'; }
registry() { awk -F'|' -v r="$1" '$1==r{print $2}' `+in("registry")+` 2>/dev/null; }
# A registry no request reaches, as buildx says it: Go's words for a request with no answer; one
# with an answer in dir/answers, what buildx says of it.
case "$all" in
  'buildx imagetools '*)
    if grep -qxF -- "$ref" `+in("unreachable")+` 2>/dev/null; then
      host=${ref%%/*}
      echo "ERROR: failed to do request: Head \"https://$host/v2/x/manifests/1\": dial tcp: lookup $host on 127.0.0.53:53: no such host" >&2
      exit 1
    fi
    a=`+in("answers")+`/$(printf '%s' "$ref" | tr '/:@' '___'); [ -f "$a" ] && { cat "$a" >&2; exit 1; } ;;
esac
case "$all" in
  'pull -q '*|'pull '*)
    grep -qxF -- "$ref" `+in("fails")+` 2>/dev/null && exit 1
    case "$all" in
      'pull -q '*) echo "$ref" ;;
      *) echo "$ref: Pulling from a registry"; d=$(registry "$ref"); case $ref in *@*) d=${ref#*@} ;; esac; [ -n "$d" ] && echo "Digest: $d"; echo "Status: Downloaded newer image for $ref" ;;
    esac ;;
  'buildx imagetools inspect --raw '*)
    # What a registry serves for a ref (fakeManifest), nothing for one it does not know; the
    # read of a ref listed in dir/slowread says dir/reading and hangs on a child of its own, a
    # registry that answers nothing.
    grep -qxF -- "$ref" `+in("slowread")+` 2>/dev/null && { sleep 30 & touch `+in("reading")+`; wait; }
    f=`+in("raw")+`/$(printf '%s' "$ref" | tr '/:@' '___'); [ -f "$f" ] || { echo "ERROR: $ref: not found" >&2; exit 1; }; cat "$f" ;;
  'version --format '*) echo "linux amd64" ;;
  'container inspect --format {{range .NetworkSettings.Networks}}'*|'network ls -q --no-trunc --filter '*) echo netid ;;
  'info --format '*) echo '[[driver-type io.containerd.snapshotter.v1]]' ;;
  'buildx version') echo "github.com/docker/buildx v0.38.2 e25e2b7a4b6a" ;;
  'buildx imagetools create '*)
    # A copy of what the registry serves for the ref (fakeManifest's layout), none for one it
    # does not, or one listed in dir/uncopied; with dir/slowcopy, it says dir/copying once
    # the copy is there and then hangs on a child of its own (as the docker CLI runs its
    # buildx plugin), its pid in dir/child, for a signal to cut it.
    dest=; while [ $# -gt 0 ]; do [ "$1" = --tag ] && dest=${2#oci-layout://} && dest=${dest%:claim}; shift; done
    # As buildx says a copy's blob refused (403) and one its registry has not.
    refused() { echo "ERROR: httpReadSeeker: failed open: unexpected status from GET request to https://${ref%%/*}/v2/x/blobs/${ref#*@}: 403 Forbidden" >&2; exit 1; }
    grep -qxF -- "$ref" `+in("uncopied")+` 2>/dev/null && refused
    l=`+in("layouts")+`/$(printf '%s' "$ref" | tr '/:@' '___')
    [ -d "$l" ] || { echo "ERROR: httpReadSeeker: failed open: could not fetch content descriptor ${ref#*@} (application/vnd.oci.image.config.v1+json) from remote: not found" >&2; exit 1; }
    mkdir -p "$dest" && cp -R "$l/." "$dest" || exit 1
    [ -f `+in("slowcopy")+` ] && { sleep 30 & echo $! >`+in("child")+`; touch `+in("copying")+`; wait; }
    true ;;
  'load')
    # Docker's load: the name its index gives, said as Docker says it (familiar), and the image
    # put first in the store under it, its id the manifest's digest, its labels those of an
    # image of that digest the store has (the same config, by content); one listed in
    # dir/unpacked says Docker's unpacking error after, and exits 0, as Docker does; with
    # dir/loadsays, it says that file instead, and with dir/loadid the image goes by that id;
    # with dir/slowload, it says dir/loading and hangs on a child of its own.
    [ -f `+in("slowload")+` ] && { sleep 30 & touch `+in("loading")+`; wait; }
    d=$(mktemp -d) && tar -xf - -C "$d"
    name=$(sed -n 's/.*"io.containerd.image.name":"\([^"]*\)".*/\1/p' "$d/index.json")
    fam=${name#docker.io/library/}; fam=${fam#docker.io/}
    echo "load $name" >>`+in("calls")+`
    if [ -f `+in("loadsays")+` ]; then cat `+in("loadsays")+`; else echo "Loaded image: $fam"; fi
    if grep -qxF -- "$fam" `+in("unpacked")+` 2>/dev/null; then echo "Error unpacking image $fam: content digest not found"; exit 0; fi
    ls=$(field "$(entry "$fam")" 5); [ -n "$ls" ] || ls='{}'
    id=${fam#*@}; [ -f `+in("loadid")+` ] && id=$(cat `+in("loadid")+`)
    { echo "$fam|$id|$fam||$ls"; cat `+in("store")+` 2>/dev/null || true; } >"$d/store" && cat "$d/store" >`+in("store")+` ;;
  'compose version --short') echo "${FAKE_COMPOSE_VERSION:-2.40.0}" | grep -v '^$' || echo 2.40.0 ;;
  'tag '*|'image rm '*) ;;
  'image ls '*) cat `+in("names")+` 2>/dev/null ;;
  'buildx inspect '*) ;;
  'buildx build '*) cat >/dev/null ;;
  'ps -a '*)
    # What runs, as the door reads whose each container is: dir/psrows, nothing without it; a
    # read that fails with dir/psfails, and one slow by dir/psslow's seconds, dir/listing made
    # as it starts.
    [ ! -f `+in("psslow")+` ] || { : >`+in("listing")+`; sleep "$(cat `+in("psslow")+`)"; }
    [ -f `+in("psfails")+` ] && exit 1
    cat `+in("psrows")+` 2>/dev/null; true ;;
  'ps -aq --no-trunc --filter '*) cut -d'|' -f1 `+in("containers")+` 2>/dev/null ;;
  'inspect --type container '*)
    [ -f `+in("inspectfails")+` ] && exit 1
    e=$(awk -F'|' -v r="$ref" '$1==r' `+in("containers")+` 2>/dev/null | head -1); [ -n "$e" ] || exit 1
    case "$all" in
      *'{{json .Mounts}}'*) field "$e" 3 ;;
      *) printf '%s %s\n' "$(field "$e" 1)" "$(field "$e" 2)" ;;
    esac ;;
  'compose '*' config --format json')
    # Compose's reading of profiles, of the file on stdin (kept in dir/configread): a service
    # with profiles is active only under one of those asked.
    cat >`+in("configread")+`
    perl -MJSON::PP -e 'my @p; for (my $i = 0; $i < @ARGV; $i++) { push @p, $ARGV[$i+1] if $ARGV[$i] eq "--profile" }
      local $/; my $f = decode_json(<STDIN>); my %asked = map { $_ => 1 } @p;
      for my $s (keys %{$f->{services}}) { my $pr = $f->{services}{$s}{profiles} or next; delete $f->{services}{$s} if @$pr && !grep { $asked{$_} } @$pr }
      print encode_json($f)' -- "$@" <`+in("configread")+` ;;
  'compose '*)
    f=; e=; while [ $# -gt 0 ]; do [ "$1" = -f ] && f=$2; [ "$1" = --env-file ] && e=$2; shift; done
    # The file of variables the door handed over, from its start, between its marks.
    case $e in /dev/fd/*) echo "ENVFILE<<"; perl -e 'open(F, "<&=", $ARGV[0]) or die; seek(F, 0, 0); print while <F>;' "${e#/dev/fd/}"; echo ">>ENVFILE" ;; esac
    echo "ARGS: $all"
    echo "CONFIG: $DOCKER_CONFIG"
    echo "DIR: $(pwd)"
    # Whether a lock file is free to a try exclusive of its own: 0 free, 1 held.
    if [ -n "${FAKE_PROBE:-}" ]; then
      perl -e 'use Fcntl ":flock"; open(my $f, "<", $ARGV[0]) or exit 2; exit(flock($f, LOCK_EX|LOCK_NB) ? 0 : 1)' "$FAKE_PROBE"
      echo "PROBE: $?"
    fi
    # The file's descriptor was written and then handed over at its end: from its start.
    perl -e 'open(F, "<&=", $ARGV[0]) or die; seek(F, 0, 0); print while <F>;' "${f#/dev/fd/}" ;;
  'image inspect '*)
    # With dir/inspectdown, Docker's daemon does not answer the read, as Docker says it.
    [ -f `+in("inspectdown")+` ] && { echo "Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?" >&2; exit 1; }
    e=$(entry "$ref"); [ -n "$e" ] || { echo "Error: No such image: $ref" >&2; exit 1; }
    id=$(field "$e" 2); ds=$(field "$e" 3); ts=$(field "$e" 4); ls=$(field "$e" 5); [ -n "$ls" ] || ls='{}'
    case "$all" in
      *'{{.Id}}{{range .RepoTags}} {{.}}{{end}}'*) printf '%s %s\n' "$id" "$ts" ;;
      *'{{json .Config.Labels}}'*) echo "$ls" ;;
      *) printf '{"Id":"%s","RepoTags":%s,"RepoDigests":%s,"Config":{"Labels":%s}}\n' "$id" "$(tojson "$ts")" "$(tojson "$ds")" "$ls" ;;
    esac ;;
esac
`, 0o755)
	return docker
}

// fakeManifest has the fake registry of doorImageFake serve body for each of refs and for the
// first one's repository at body's digest, which it returns: a manifest, or an index. For a
// manifest of plainManifest's, it also writes the OCI layout imagetools would copy of it, by
// that digest: the manifest and its config, each under its hash.
func fakeManifest(t *testing.T, dir, body string, refs ...string) string {
	t.Helper()
	d := digestOf([]byte(body))
	key := strings.NewReplacer("/", "_", ":", "_", "@", "_").Replace
	for _, r := range append(refs, images.RepoOf(refs[0])+"@"+d) {
		write(t, filepath.Join(dir, "raw", key(r)), body, 0o644)
	}
	var m struct {
		Annotations map[string]string `json:"annotations"`
	}
	if json.Unmarshal([]byte(body), &m) == nil && m.Annotations["x-config"] != "" {
		layout := filepath.Join(dir, "layouts", key(images.RepoOf(refs[0])+"@"+d))
		blob := func(data string) {
			write(t, filepath.Join(layout, "blobs", "sha256", strings.TrimPrefix(digestOf([]byte(data)), "sha256:")), data, 0o644)
		}
		blob(body)
		blob(m.Annotations["x-config"])
		write(t, filepath.Join(layout, "index.json"), `{"schemaVersion":2,"manifests":[{"digest":"`+d+`","annotations":{"org.opencontainers.image.ref.name":"claim"}}]}`, 0o644)
		write(t, filepath.Join(layout, "oci-layout"), `{"imageLayoutVersion":"1.0.0"}`, 0o644)
	}
	return d
}

// spoilCopy spoils the copy fakeManifest wrote of ref (<repo>@<digest>): its config, config,
// replaced by other bytes under the same name, as a registry serving other bytes than it names.
// It gives what puts it back.
func spoilCopy(t *testing.T, dir, ref, config string) func() {
	t.Helper()
	path := filepath.Join(dir, "layouts", strings.NewReplacer("/", "_", ":", "_", "@", "_").Replace(ref), "blobs", "sha256", strings.TrimPrefix(digestOf([]byte(config)), "sha256:"))
	write(t, path, strings.Repeat("x", len(config)), 0o644)
	return func() { write(t, path, config, 0o644) }
}

// plainManifest is an image manifest's body, its config named for name: a config blob of its
// own, which its annotation carries for fakeManifest's layout.
func plainManifest(name string) string {
	config := `{"name":"` + name + `"}`
	return `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"digest":"` + digestOf([]byte(config)) + `","size":` + strconv.Itoa(len(config)) + `},"layers":[],"annotations":{"x-config":` + strconv.Quote(config) + `}}`
}

// A start runs an image of this project's by name (a build's, a hold of its own, devopsy's
// util image: names only this project or the deploy user writes, under this project's
// lock), or one it claims first: copied by the door's client with its own registry logins and
// loaded, the id then recorded in its space with the name asked, so the next start reads that
// name by the record, whatever the server's name holds, and asks the registry nothing.
// One already on disk that another project claimed (a private one with that project's
// login), or a name without a host the deploy user built (blog-prod-web, a registry's name to
// the door), or an id alone, is refused when this project's claim of it fails, and another's
// build name or hold is never claimed at all.
//
// A claimed image goes to compose pinned, `<image as given>@<digest>`, the digest the
// image has in the service's repository (as the devopsy.digest label chooses it, the tag
// kept so docker ps shows it, a reference by digest kept as given): the name is anyone's
// on the server to move between this check and compose's create (another project's pull of
// a tag its registry moved, the deploy user's build of a Docker Hub name), and Docker
// resolves repo:tag@digest by the digest. The digest, the labels read and the id recorded
// are the image the project's claim loaded, read by digest or id, never by the name again
// after the load; an image with no digest in its repository never goes by its plain name.
func TestDoorStartsItsOwnOrClaimedImages(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	fake := doorImageFake(t, dir)
	store := func(lines ...string) { write(t, filepath.Join(dir, "store"), strings.Join(lines, "\n")+"\n", 0o644) }
	private := "registry.example.com/blog/private"
	labelled := "registry.example.com/blog/labelled"
	// What the registries serve: a manifest for each, by its tag and its digest.
	p1 := fakeManifest(t, dir, plainManifest("private"), private+":1")
	l1 := fakeManifest(t, dir, plainManifest("labelled"), labelled+":1")
	bb := fakeManifest(t, dir, plainManifest("busybox"), "busybox:1.37")
	store(
		// Pulled under two repositories, a mirror's digest first: the pin is this one's.
		private+":1|sha256:p1|other.example.com/mirror@sha256:zz "+private+"@"+p1+"||{}",
		private+"@"+p1+"|sha256:p1|"+private+"@"+p1+"||{}",
		labelled+":1|sha256:l1|"+labelled+"@"+l1+"||{\"devopsy.role\":\"proxy\"}",
		labelled+"@"+l1+"|sha256:l1|"+labelled+"@"+l1+"||{\"devopsy.role\":\"proxy\"}",
		"blog-prod-web|sha256:b1||blog-prod-web blog-prod-web:latest|{}",
		"blog-prod-web:latest|sha256:b1||blog-prod-web blog-prod-web:latest|{}",
		"devopsy.internal/blog-prod/web|sha256:b2||devopsy.internal/blog-prod/web|{}",
		"registry.example.com/app:2|sha256:a2|registry.example.com/app@sha256:a2||{}",
		"registry.example.com/app:devopsy-blog-prod-20260101000000|sha256:a2|registry.example.com/app@sha256:a2||{}",
		"sha256:0123|sha256:0123|||{}",
		"devopsy.internal/shop-prod/web|sha256:s1||devopsy.internal/shop-prod/web|{}",
		"busybox:devopsy-shop-prod-20260101000000|sha256:bb|busybox@"+bb+"|busybox:devopsy-shop-prod-20260101000000|{}",
		"busybox@"+bb+"|sha256:bb|busybox@"+bb+"||{}",
		remote.UtilImage+"|sha256:u4|||{}",
		"loaded:1|sha256:n1||loaded:1|{}",
	)
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: dir, Others: []string{"blog"}}, real: fake, imagesRoot: dir}
	calls := filepath.Join(dir, "calls")
	// start checks a file naming image, and says what compose then gets as the image.
	start := func(image string) (string, error) {
		t.Helper()
		os.Remove(calls)
		file := map[string]any{"name": "shop-prod", "services": map[string]any{"web": map[string]any{"image": image}}}
		err := side.checkImageLabels(file, filepath.Join(dir, "none.json"), nil)
		got, _ := file["services"].(map[string]any)["web"].(map[string]any)["image"].(string)
		return got, err
	}
	// pulled says the start claimed an image: the door's copy of it, which only a claim makes.
	pulled := func() bool { return strings.Contains(readString(calls), "imagetools create ") }
	pin := private + ":1@" + p1
	if got, err := start(private + ":1"); err != nil || !pulled() || got != pin {
		t.Errorf("claimed by its pull (%v), pulled %v, goes to compose as %q, want %q:\n%s", err, pulled(), got, pin, readString(calls))
	}
	// Docker's containerd store names an image by its manifest's digest, and the record the
	// name asked beside it, which the door reads that name by from then.
	if got := readString(side.policy.ImagesFile()); got != p1+"\t"+private+":1\n" {
		t.Errorf("the record: %q", got)
	}
	// The claim copied the manifest's digest, never the name, as the registry serves it, loaded
	// it under its canonical name by that digest, Docker's daemon asking no registry (no pull)
	// and no builder building anything, and wrote no name but its hold: the name asked is the
	// server's (here another's image), which the record answers for this project.
	c := readString(calls)
	for _, l := range strings.Split(c, "\n") {
		if strings.HasPrefix(l, "tag ") && strings.HasSuffix(l, " "+private+":1") {
			t.Errorf("a claim wrote the name asked, the server's: %s", l)
		}
	}
	if strings.Contains(c, "\npull ") {
		t.Errorf("a claim had Docker's daemon pull:\n%s", c)
	}
	if strings.Contains(c, "buildx build ") {
		t.Errorf("a claim built on the project's builder:\n%s", c)
	}
	for _, want := range []string{"imagetools create --prefer-index=false --tag oci-layout://", "\nload " + private + "@" + p1 + "\n", "\ntag " + private + "@" + p1 + " " + images.ClaimHold(private, "shop", p1) + "\n"} {
		if !strings.Contains(c, want) {
			t.Errorf("a claim with no %q:\n%s", want, c)
		}
	}
	// Claimed already, its plain name still on another's image (sha256:p1, the store's): the
	// start goes by the record, asking the registry nothing, not even the manifest's digest.
	side.policy.Images, side.policy.Names = claimedImages(side.policy.ImagesFile())
	// A vet and the door's generations (TestDoorStartHoldsItsGeneration), whose lock file the
	// fake docker probes (FAKE_PROBE).
	if vet := os.Getenv("DEVOPSY_TEST_DOOR_VET"); vet != "" {
		side.vets = []remote.DoorVet{{Label: "vetted.*", Command: vet}}
	}
	side.gens = generations{doorDir: os.Getenv("DEVOPSY_TEST_DOOR_GENERATIONS")}
	side.env = append(side.env, "FAKE_PROBE="+os.Getenv("FAKE_PROBE"))
	if got, err := start(private + ":1"); err != nil || strings.Contains(readString(calls), "imagetools") || got != pin {
		t.Errorf("claimed already (%v), goes to compose as %q, asking its registry:\n%s", err, got, readString(calls))
	}
	// A copy its registry spoiled (a blob not its hash): refused before anything loads,
	// nothing recorded.
	restore := spoilCopy(t, dir, labelled+"@"+l1, `{"name":"labelled"}`)
	if _, err := start(labelled + ":1"); err == nil || !strings.Contains(err.Error(), "is not its hash") || strings.Contains(readString(calls), "\nload ") {
		t.Errorf("a copy not its hash: %v\n%s", err, readString(calls))
	}
	if got := readString(side.policy.ImagesFile()); strings.Contains(got, l1) {
		t.Errorf("a copy not its hash recorded: %q", got)
	}
	restore()
	if _, err := start(labelled + ":1"); err == nil || !slices.Contains(report.Details(err), "label: devopsy.role") {
		t.Errorf("a claimed image labelled devopsy.role: %v %q", err, report.Details(err))
	}
	for _, image := range []string{"registry.example.com/app:2", "sha256:0123", "blog-prod-web", "blog-prod-web:latest"} {
		if _, err := start(image); err == nil || !strings.Contains(err.Error(), "its registry gives this project's logins no such image") {
			t.Errorf("%s, another's, ran: %v", image, err)
		}
	}
	// A build blog runs is under devopsy's name for it, which only the door writes for blog:
	// never pulled over.
	if _, err := start("devopsy.internal/blog-prod/web"); err == nil || pulled() || !strings.Contains(err.Error(), "a build's name") {
		t.Errorf("blog's build ran or pulled (%v):\n%s", err, readString(calls))
	}
	if _, err := start("registry.example.com/app:devopsy-blog-prod-20260101000000"); err == nil || pulled() {
		t.Errorf("another's hold pulled or ran (%v):\n%s", err, readString(calls))
	}
	// Its own built image, its own hold and devopsy's util image need no claim, and go by the
	// id read: the project's own build or tag in another environment moves the name before
	// compose's create, and a one-off container's run holds nothing for as long as it runs.
	for image, id := range map[string]string{"devopsy.internal/shop-prod/web": "sha256:s1", "busybox:devopsy-shop-prod-20260101000000": "sha256:bb", remote.UtilImage: "sha256:u4"} {
		if got, err := start(image); err != nil || pulled() || got != id {
			t.Errorf("its own %s (%v), pulled %v, goes to compose as %q:\n%s", image, err, pulled(), got, readString(calls))
		}
	}
	// A reference by digest is a pin already: claimed, and kept as given.
	if got, err := start("busybox@" + bb); err != nil || !pulled() || got != "busybox@"+bb {
		t.Errorf("a reference by digest (%v), pulled %v, goes to compose as %q:\n%s", err, pulled(), got, readString(calls))
	}
	// An image the project claimed that has no digest in its repository (loaded here, named
	// by hand) and that its registry does not serve: refused, or pinned by what it has (its
	// id), never started by its plain name, which the check did not pin.
	side.policy.Images = append(side.policy.Images, "sha256:n1")
	if got, err := start("loaded:1"); err == nil && got == "loaded:1" {
		t.Errorf("an image with no digest in its repository goes to compose by its plain name")
	}
	// An index: the claim takes the entry for the daemon's platform (linux amd64 here),
	// copied, loaded and pinned by that manifest's digest, never the index's, which imagetools'
	// copy and Docker's load could each resolve to another entry.
	amd := fakeManifest(t, dir, plainManifest("multi-amd64"), "registry.example.com/multi:amd64")
	arm := fakeManifest(t, dir, plainManifest("multi-arm64"), "registry.example.com/multi:arm64")
	fakeManifest(t, dir, `{"schemaVersion":2,"manifests":[{"digest":"`+arm+`","platform":{"os":"linux","architecture":"arm64","variant":"v8"}},{"digest":"`+amd+`","platform":{"os":"linux","architecture":"amd64"}}]}`, "registry.example.com/multi:1")
	store("registry.example.com/multi@" + amd + "|sha256:ma|registry.example.com/multi@" + amd + "||{}")
	if got, err := start("registry.example.com/multi:1"); err != nil || got != "registry.example.com/multi:1@"+amd || !strings.Contains(readString(calls), " registry.example.com/multi@"+amd+"\n") {
		t.Errorf("an index (%v) goes to compose as %q, want its amd64 entry:\n%s", err, got, readString(calls))
	}
	// One whose entry for the platform is itself an index, or that has none, is refused.
	nested := fakeManifest(t, dir, `{"schemaVersion":2,"manifests":[{"digest":"`+amd+`","platform":{"os":"linux","architecture":"amd64"}}]}`, "registry.example.com/nested:inner")
	fakeManifest(t, dir, `{"schemaVersion":2,"manifests":[{"digest":"`+nested+`","platform":{"os":"linux","architecture":"amd64"}}]}`, "registry.example.com/nested:1")
	fakeManifest(t, dir, `{"schemaVersion":2,"manifests":[{"digest":"`+arm+`","platform":{"os":"linux","architecture":"arm64"}}]}`, "registry.example.com/armonly:1")
	for image, why := range map[string]string{"registry.example.com/nested:1": "no image manifest", "registry.example.com/armonly:1": "no image for linux/amd64"} {
		if _, err := start(image); err == nil || !strings.Contains(err.Error(), why) || pulled() {
			t.Errorf("%s (%v), pulled %v:\n%s", image, err, pulled(), readString(calls))
		}
	}
	// The swap: right after the claim's pull, something else lands on the name (the deploy
	// user's own build of mongo-express:1, or another pull of a tag the registry moved),
	// with a registry digest of its own, as Docker's containerd store gives built images.
	// The pull went by the registry's digest; that is what the pin and the record must be.
	hh := fakeManifest(t, dir, plainManifest("mongo-express"), "mongo-express:1")
	store(
		"mongo-express:1|sha256:mmm|mongo-express@sha256:mmm|mongo-express:1|{}",
		"mongo-express@"+hh+"|sha256:hhh|mongo-express@"+hh+"||{}",
	)
	if got, err := start("mongo-express:1"); err != nil || !pulled() || got != "mongo-express:1@"+hh {
		t.Errorf("a name moved right after its pull (%v), pulled %v, goes to compose as %q, want the registry's digest:\n%s", err, pulled(), got, readString(calls))
	}
	if got := readString(side.policy.ImagesFile()); !strings.Contains(got, hh) || strings.Contains(got, "sha256:mmm") {
		t.Errorf("the record after the swap holds the name's image, not the pull's: %q", got)
	}
	// Its image gone since (the project's pruning took its last name): the record's entry reads
	// nothing, and the start claims it again.
	store(private + ":1|sha256:p1|other.example.com/mirror@sha256:zz " + private + "@" + p1 + "||{}")
	if got, err := start(private + ":1"); err != nil || !pulled() || got != pin {
		t.Errorf("a start after a pruning took its image (%v), pulled %v, goes to compose as %q:\n%s", err, pulled(), got, readString(calls))
	}
	// A plain name the project claimed onto an older image of its own, and claimed since onto a
	// newer: the record's newer claim, never what the name holds.
	store(
		"registry.example.com/shop/web:3|sha256:o1|registry.example.com/shop/web@sha256:o1|registry.example.com/shop/web:3|{}",
		"registry.example.com/shop/web@sha256:o1|sha256:o1|registry.example.com/shop/web@sha256:o1|registry.example.com/shop/web:3|{}",
		"registry.example.com/shop/web@sha256:n1|sha256:n1|registry.example.com/shop/web@sha256:n1||{}",
	)
	side.policy.Images = append(side.policy.Images, "sha256:o1", "sha256:n1")
	side.policy.Names["registry.example.com/shop/web:3"] = "sha256:n1"
	if got, err := start("registry.example.com/shop/web:3"); err != nil || pulled() || got != "registry.example.com/shop/web:3@sha256:n1" {
		t.Errorf("a name on an older claim (%v), pulled %v, goes to compose as %q, want its newer claim:\n%s", err, pulled(), got, readString(calls))
	}
	// Two services on one image in one file: the first's claim records it, and the second
	// goes by that record, claimed once.
	two := fakeManifest(t, dir, plainManifest("two"), "registry.example.com/two:1")
	store()
	os.Remove(calls)
	file := map[string]any{"name": "shop-prod", "services": map[string]any{
		"a": map[string]any{"image": "registry.example.com/two:1"}, "b": map[string]any{"image": "registry.example.com/two:1"},
	}}
	if err := side.checkImageLabels(file, filepath.Join(dir, "none.json"), nil); err != nil || strings.Count(readString(calls), "imagetools inspect ") != 1 {
		t.Errorf("two services on one image (%v) claim it more than once:\n%s", err, readString(calls))
	}
	for _, svc := range []string{"a", "b"} {
		if got := file["services"].(map[string]any)[svc].(map[string]any)["image"]; got != "registry.example.com/two:1@"+two {
			t.Errorf("%s goes to compose as %v", svc, got)
		}
	}
}

// What compose receives for a verb that creates a container (up, create, run) is the
// checked file with its pins and pull_policy never on every service, marshalled after the
// image check: marshalled before it, the file carries the plain names the check pinned in its
// map alone, and an image gone after the claim would be Docker's daemon's to pull. Its
// DOCKER_CONFIG is an empty directory of the door's,
// closed to writes, for any verb that needs no logins: unset, compose reads the deploy user's
// own, its logins, helpers and plugins. A day-old work directory goes, as with every other
// request. In a helper process (doorComposeHelper), since the door
// execs compose, here the fake docker, which prints the file it was given.
func TestDoorComposeHandsThePinnedFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	doorImageFake(t, dir)
	// The door reads the project's tree as its user, through sudo: a path is itself.
	write(t, filepath.Join(dir, "sudo"), "#!/bin/sh\nshift 5\n[ \"$1\" = real ] || exit 1\nprintf '%s\\n' \"$2\"\n", 0o755)
	private := "registry.example.com/blog/private"
	p1 := fakeManifest(t, dir, plainManifest("private"), private+":1")
	write(t, filepath.Join(dir, "store"), private+"@"+p1+"|sha256:p1|"+private+"@"+p1+"||{}\n", 0o644)
	empty := filepath.Join(dir, "space", "docker-empty")
	// What a door killed mid-claim left a day ago goes with the next compose request.
	left := filepath.Join(dir, "space", "work", "shop-1")
	write(t, filepath.Join(left, "layout", "index.json"), "{}", 0o644)
	if err := os.Chtimes(left, time.Now().Add(-25*time.Hour), time.Now().Add(-25*time.Hour)); err != nil {
		t.Fatal(err)
	}
	for _, verb := range []string{"up -d", "create", "run --rm web true", "down"} {
		c := exec.Command(os.Args[0], "-test.run", "^$")
		c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_VERB="+verb, "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		out, err := c.CombinedOutput()
		if err != nil {
			t.Errorf("%s: the door did not exec compose (%v):\n%s", verb, err, out)
			continue
		}
		var file struct {
			Services map[string]struct {
				Image      string
				PullPolicy string `json:"pull_policy"`
			}
		}
		_, body, ok := strings.Cut(string(out), "\n{")
		if !ok || json.Unmarshal([]byte("{"+body), &file) != nil {
			t.Errorf("%s: compose got no file:\n%s", verb, out)
			continue
		}
		want, policy, config := private+":1@"+p1, "never", empty
		if verb == "down" {
			want, policy = private+":1", ""
		}
		if got := file.Services["web"]; got.Image != want || got.PullPolicy != policy {
			t.Errorf("%s: compose got web's image as %q, pull_policy %q, want %q and %q:\n%s", verb, got.Image, got.PullPolicy, want, policy, out)
		}
		if !strings.Contains(string(out), "\nCONFIG: "+config+"\n") {
			t.Errorf("%s: compose's DOCKER_CONFIG is not %s:\n%s", verb, config, out)
		}
	}
	if _, err := os.Stat(left); err == nil {
		t.Errorf("a compose request left a day-old work directory: %s", left)
	}
	// A down by name, a request of its own, too.
	c := exec.Command(os.Args[0], "-test.run", "^$")
	c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_DOWN=-v", "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if out, _ := c.CombinedOutput(); !strings.Contains(string(out), "ARGS: compose -p shop-prod down -v\nCONFIG: "+empty+"\nDIR: /\n") {
		t.Errorf("a down by name: compose's DOCKER_CONFIG is not %s, or it runs elsewhere than /, where no compose file is anyone's:\n%s", empty, out)
	}
	if fi, err := os.Stat(empty); err != nil || fi.Mode().Perm() != 0o500 {
		t.Errorf("the empty config: %v %v", fi, err)
	} else if entries, _ := os.ReadDir(empty); len(entries) > 0 {
		t.Errorf("the empty config holds %v", entries)
	}
}

// A compose request with no verb is refused, never run: the door reads its verb before
// CheckVerb would say it has none, and a panic there exits 2, which its caller reads as a
// refusal with no words. In a helper process (doorComposeHelper).
func TestDoorComposeWithNoVerbIsRefused(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	doorImageFake(t, dir)
	write(t, filepath.Join(dir, "sudo"), "#!/bin/sh\nshift 5\n[ \"$1\" = real ] || exit 1\nprintf '%s\\n' \"$2\"\n", 0o755)
	c := exec.Command(os.Args[0], "-test.run", "^$")
	c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_VERB=", "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := c.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || strings.Contains(string(out), "ARGS: ") || !strings.Contains(string(out), "no compose command") {
		t.Errorf("a compose request with no verb (%v):\n%s", err, out)
	}
}

// The values of what exec or run names alone (-e NAME) reach compose in a file of variables
// the door writes, never on its command line: compose's parser gives each back as it is, and
// the file holds nothing else.
// What CheckVerb or TakeEnvValues refuses, compose does not run. In a helper process (doorComposeHelper), since the door
// execs compose, here the fake docker.
func TestDoorComposeHandsTheValuesInAFileOfVariables(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	doorImageFake(t, dir)
	write(t, filepath.Join(dir, "sudo"), "#!/bin/sh\nshift 5\n[ \"$1\" = real ] || exit 1\nprintf '%s\\n' \"$2\"\n", 0o755)
	private := "registry.example.com/blog/private"
	p1 := fakeManifest(t, dir, plainManifest("private"), private+":1")
	write(t, filepath.Join(dir, "store"), private+"@"+p1+"|sha256:p1|"+private+"@"+p1+"||{}\n", 0o644)
	run := func(verb string, values map[string]string, env ...string) (string, error) {
		f := map[string]any{"name": "shop-prod", "services": map[string]any{"web": map[string]any{
			"image": private + ":1", "user": "10001:10001", "security_opt": []any{"no-new-privileges"},
		}}}
		if values != nil {
			f[door.EnvValuesKey] = values
		}
		file, err := json.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		c := exec.Command(os.Args[0], "-test.run", "^$")
		c.Env = append(append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_VERB="+verb, "DEVOPSY_TEST_DOOR_FILE="+string(file),
			"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH")), env...)
		out, err := c.CombinedOutput()
		return string(out), err
	}
	// Quoting itself is cli.DotenvLine's (TestDotenvLineRoundTrip): here, that it reaches compose.
	values := map[string]string{"QUOTES": `a "b" 'c' \' $HOME # not a comment`, "LINES": "one\ntwo", "EMPTY": ""}
	verb := "run --rm -T -e QUOTES --env=LINES -e EMPTY web true"
	out, err := run(verb, values)
	_, rest, ok := strings.Cut(out, "ENVFILE<<\n")
	envFile, _, ok2 := strings.Cut(rest, ">>ENVFILE\n")
	if err != nil || !ok || !ok2 {
		t.Fatalf("compose got no file of variables (%v):\n%s", err, out)
	}
	got, err := dotenv.UnmarshalBytesWithLookup([]byte(envFile), func(string) (string, bool) { return "looked up", true })
	if err != nil || !maps.Equal(got, values) {
		t.Errorf("compose reads the values as %q (%v), want %q:\n%s", got, err, values, envFile)
	}
	args := out[strings.Index(out, "ARGS: "):]
	args, _, _ = strings.Cut(args, "\n")
	if !strings.HasSuffix(args, " "+verb) || strings.Contains(args, "not a comment") {
		t.Errorf("compose's command line is not the verb as asked, with no value: %s", args)
	}
	for _, tt := range []struct {
		verb   string
		values map[string]string
	}{
		// One of each site's refusals, which their own tests cover whole (TestCheckVerb..., TestTakeEnvValues).
		{"run --rm -e A web true", map[string]string{"A": "1", "B": "2"}},
		{"run --rm -e COMPOSE_PROFILES web true", map[string]string{"COMPOSE_PROFILES": "x"}},
	} {
		if out, err := run(tt.verb, tt.values); err == nil || strings.Contains(out, "ARGS: ") {
			t.Errorf("%s with %q: compose ran (%v):\n%s", tt.verb, tt.values, err, out)
		}
	}
	// A compose below its floor takes every name of the file as its own setting, and one whose
	// version it cannot read may: the door hands it no value (composeAtFloor).
	for _, version := range []string{"2.39.2", "garbage"} {
		if out, err := run(verb, values, "FAKE_COMPOSE_VERSION="+version); err == nil || strings.Contains(out, "ARGS: ") || !strings.Contains(out, "refused: a variable named alone: compose here ") {
			t.Errorf("compose %s was handed the values (%v):\n%s", version, err, out)
		}
	}
	// The control: no values, no file of variables, compose's .env none, whatever its version.
	if out, err := run("run --rm web true", nil, "FAKE_COMPOSE_VERSION=2.39.2"); err != nil || strings.Contains(out, "ENVFILE<<") || !strings.Contains(out, " --env-file /dev/null ") {
		t.Errorf("with no values compose got a file of variables (%v):\n%s", err, out)
	}
}

// A value handed over for a name the door's own environment sets is refused before the vets
// run, as every check runs before what it protects changes: a vet writes on the user's behalf
// (its bumps, its own records) for a start the door has not refused (door.TakeEnvValues).
func TestDoorRefusesTheDoorsOwnNameBeforeTheVets(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	doorImageFake(t, dir)
	write(t, filepath.Join(dir, "sudo"), "#!/bin/sh\nshift 5\n[ \"$1\" = real ] || exit 1\nprintf '%s\\n' \"$2\"\n", 0o755)
	private := "registry.example.com/blog/private"
	p1 := fakeManifest(t, dir, plainManifest("private"), private+":1")
	write(t, filepath.Join(dir, "store"), private+"@"+p1+"|sha256:p1|"+private+"@"+p1+"||{}\n", 0o644)
	vet, seen := filepath.Join(dir, "vet"), filepath.Join(dir, "seen")
	write(t, vet, "#!/bin/sh\ncat >/dev/null\ntouch "+seen+"\n", 0o755)
	run := func(verb string, values map[string]string) (string, error) {
		os.Remove(seen)
		file, err := json.Marshal(map[string]any{"name": "shop-prod", door.EnvValuesKey: values, "services": map[string]any{"web": map[string]any{
			"image": private + ":1", "user": "10001:10001", "security_opt": []any{"no-new-privileges"}, "labels": map[string]any{"vetted.x": "1"},
		}}})
		if err != nil {
			t.Fatal(err)
		}
		c := exec.Command(os.Args[0], "-test.run", "^$")
		c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_VERB="+verb, "DEVOPSY_TEST_DOOR_FILE="+string(file),
			"DEVOPSY_TEST_DOOR_VET="+vet, "DEVOPSY_TEST_DOOR_GENERATIONS="+filepath.Join(dir, "door"), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		out, err := c.CombinedOutput()
		return string(out), err
	}
	if out, err := run("run --rm -T -e PATH web true", map[string]string{"PATH": "/evil"}); err == nil || strings.Contains(out, "ARGS: ") || fileExists(seen) {
		t.Errorf("run -e PATH: compose ran or the vet ran before the refusal (%v, vet ran: %v):\n%s", err, fileExists(seen), out)
	}
	// The control: a name the door's environment leaves alone runs the vet, then compose.
	if out, err := run("run --rm -T -e APP_KEY web true", map[string]string{"APP_KEY": "k"}); err != nil || !strings.Contains(out, "ARGS: ") || !fileExists(seen) {
		t.Fatalf("the control: run -e APP_KEY did not run the vet and compose (%v, vet ran: %v):\n%s", err, fileExists(seen), out)
	}
}

// A compose below its floor is refused the values of what run names alone before anything of
// its start runs, as a name of the door's own is (TestDoorRefusesTheDoorsOwnNameBeforeTheVets):
// every check runs before what it protects changes, and a claim and a vet write on the user's
// behalf (the image read from its registry, copied, loaded and tagged; a vet's bumps and its
// own records) for a start the door then refuses.
func TestDoorRefusesAComposeBelowItsFloorBeforeTheVets(t *testing.T) {
	t.Parallel()
	private := "registry.example.com/blog/private"
	// A run -e APP_KEY of an image the project has not claimed yet, with a vet, on a server of
	// its own whose compose is version: what the door said, what it asked Docker (the fake's
	// calls, its claim's read of the registry among them) and whether the vet ran.
	run := func(version string) (out, asked string, vetted bool, err error) {
		dir := t.TempDir()
		doorImageFake(t, dir)
		write(t, filepath.Join(dir, "sudo"), "#!/bin/sh\nshift 5\n[ \"$1\" = real ] || exit 1\nprintf '%s\\n' \"$2\"\n", 0o755)
		p1 := fakeManifest(t, dir, plainManifest("private"), private+":1")
		write(t, filepath.Join(dir, "store"), private+"@"+p1+"|sha256:p1|"+private+"@"+p1+"||{}\n", 0o644)
		vet, seen := filepath.Join(dir, "vet"), filepath.Join(dir, "seen")
		write(t, vet, "#!/bin/sh\ncat >/dev/null\ntouch "+seen+"\n", 0o755)
		file, err := json.Marshal(map[string]any{"name": "shop-prod", door.EnvValuesKey: map[string]string{"APP_KEY": "k"}, "services": map[string]any{"web": map[string]any{
			"image": private + ":1", "user": "10001:10001", "security_opt": []any{"no-new-privileges"}, "labels": map[string]any{"vetted.x": "1"},
		}}})
		if err != nil {
			t.Fatal(err)
		}
		c := exec.Command(os.Args[0], "-test.run", "^$")
		c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_VERB=run --rm -T -e APP_KEY web true", "DEVOPSY_TEST_DOOR_FILE="+string(file),
			"DEVOPSY_TEST_DOOR_VET="+vet, "DEVOPSY_TEST_DOOR_GENERATIONS="+filepath.Join(dir, "door"), "FAKE_COMPOSE_VERSION="+version,
			"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		o, err := c.CombinedOutput()
		return string(o), readString(filepath.Join(dir, "calls")), fileExists(seen), err
	}
	out, asked, vetted, err := run("2.39.2")
	if err == nil || strings.Contains(out, "ARGS: ") || !strings.Contains(out, "refused: a variable named alone: compose here is 2.39.2") {
		t.Fatalf("compose 2.39.2 was not refused the values (%v):\n%s", err, out)
	}
	if vetted {
		t.Errorf("the vet ran before the door refused a compose below its floor:\n%s", out)
	}
	if strings.Contains(asked, "buildx imagetools ") || strings.Contains(asked, "\nload\n") {
		t.Errorf("the door claimed the image before it refused a compose below its floor:\n%s", asked)
	}
	// The control: at the floor the door claims the image, runs the vet, then compose.
	if out, asked, vetted, err := run("2.39.3"); err != nil || !strings.Contains(out, "ARGS: ") || !vetted || !strings.Contains(asked, "buildx imagetools ") || !strings.Contains(asked, "\nload\n") {
		t.Fatalf("the control: compose 2.39.3 did not get the claim, the vet and the run (%v, vet ran: %v):\n%s\n%s", err, vetted, out, asked)
	}
}

// A judge refuses a file holding values handed over (door.EnvValuesKey) as the start it judges
// does, so it passes nothing that start refuses and no vet reads a value: its `up` names no
// variable alone, and CheckFile refuses the key, which is no compose key nor an extension.
func TestDoorJudgeTakesTheValuesAsItsStartDoes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	doorImageFake(t, dir)
	write(t, filepath.Join(dir, "sudo"), "#!/bin/sh\nshift 5\n[ \"$1\" = real ] || exit 1\nprintf '%s\\n' \"$2\"\n", 0o755)
	vet, read := filepath.Join(dir, "vet"), filepath.Join(dir, "read")
	write(t, vet, "#!/bin/sh\ncat >"+read+"\n", 0o755)
	run := func(values map[string]string, ask string) (out, vetRead string, err error) {
		os.Remove(read)
		f := map[string]any{"name": "shop-prod", "services": map[string]any{"web": map[string]any{
			"image": "registry.example.com/blog/private:1", "user": "10001:10001", "security_opt": []any{"no-new-privileges"}, "labels": map[string]any{"vetted.x": "1"},
		}}}
		if values != nil {
			f[door.EnvValuesKey] = values
		}
		file, err := json.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		c := exec.Command(os.Args[0], "-test.run", "^$")
		c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, ask, "DEVOPSY_TEST_DOOR_FILE="+string(file),
			"DEVOPSY_TEST_DOOR_VET="+vet, "DEVOPSY_TEST_DOOR_GENERATIONS="+filepath.Join(dir, "door"), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		o, err := c.CombinedOutput()
		r, _ := os.ReadFile(read)
		return string(o), string(r), err
	}
	values := map[string]string{"APP_KEY": "s3cret-value"}
	// The control: the start refuses the file, before its vet, and the judge passes it without
	// the values, its vet reading the file.
	if out, vetRead, err := run(values, "DEVOPSY_TEST_DOOR_VERB=up -d"); err == nil || strings.Contains(out, "ARGS: ") || vetRead != "" {
		t.Fatalf("the control: up -d with values handed over was not refused before its vet (%v, the vet read %q):\n%s", err, vetRead, out)
	}
	if out, vetRead, err := run(nil, "DEVOPSY_TEST_DOOR_JUDGE=vets"); err != nil || !strings.Contains(vetRead, "shop-prod") {
		t.Fatalf("the control: a judge of the file without values did not pass with its vet run (%v, the vet read %q):\n%s", err, vetRead, out)
	}
	out, vetRead, err := run(values, "DEVOPSY_TEST_DOOR_JUDGE=vets")
	if err == nil {
		t.Errorf("the judge passed a file its up is refused for:\n%s", out)
	}
	if strings.Contains(vetRead, "s3cret-value") {
		t.Errorf("the judge's vet read a value handed over:\n%s", vetRead)
	}
}

// A restart or a start says which services' containers bind another copy of a read-only part
// of the release than a start would seal now, and offers a release, which makes them again: each
// container keeps the sealed copy it was made with. The release is read and hashed as a seal
// reads it (the same content is no warning), keeping no copy; only the services the verb names
// are compared, only in containers of the file's compose name; no other verb says it; and a
// compare that fails loses only the warning, never the verb. The release is offered as a
// command by the address the caller's session carries, by the environment's placeholder without
// one or with one that is no address, and what the session carries never reaches the refusals' log. In a helper
// process (doorComposeHelper), since the door execs compose, here the fake docker.
func TestDoorWarnsOfACopyARestartKeeps(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		dir = r
	}
	doorImageFake(t, dir)
	write(t, filepath.Join(dir, "sudo"), `#!/bin/sh
shift 5
case "$1" in
  real) printf '%s\n' "$2" ;;
  tar) exec tar -C "$(dirname "$2")" -cf - -- "$(basename "$2")" ;;
  *) exit 1 ;;
esac
`, 0o755)
	code := filepath.Join(dir, "prod", "releases", "1", "code")
	write(t, filepath.Join(code, "config", "app.conf"), "one\n", 0o644)
	svc := `{"user":"10001:10001","security_opt":["no-new-privileges"],"volumes":[{"type":"bind","source":"` +
		filepath.Join(code, "config") + `","target":"/etc/app","read_only":true}]}`
	file := `{"name":"shop-prod","services":{"web":` + svc + `,"worker":` + svc + `}}`
	runWith := func(verb string, session ...string) (string, error) {
		t.Helper()
		c := exec.Command(os.Args[0], "-test.run", "^$")
		c.Env = append(append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_VERB="+verb, "DEVOPSY_TEST_DOOR_FILE="+file,
			"DEVOPSY_TEST_DOOR_DIR="+code, "DEVOPSY_TEST_DOOR_LOG="+filepath.Join(dir, "refused.log"), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH")), session...)
		out, err := c.CombinedOutput()
		return string(out), err
	}
	run := func(verb string, session ...string) string {
		t.Helper()
		out, err := runWith(verb, session...)
		if err != nil || !strings.Contains(out, "ARGS: compose ") {
			t.Fatalf("%s: compose did not run (%v):\n%s", verb, err, out)
		}
		return out
	}
	// The copy an up seals, which its containers are made with.
	var got struct {
		Services map[string]struct{ Volumes []struct{ Source string } }
	}
	out := run("up -d")
	if _, body, ok := strings.Cut(out, "\n{"); !ok || json.Unmarshal([]byte("{"+body), &got) != nil || len(got.Services["web"].Volumes) != 1 {
		t.Fatalf("up -d: compose got no file:\n%s", out)
	}
	sealedDir := filepath.Join(dir, "space", "sealed", "shop")
	copied := got.Services["web"].Volumes[0].Source
	if filepath.Dir(filepath.Dir(copied)) != sealedDir {
		t.Fatalf("up -d binds %s, no sealed copy", copied)
	}
	container := func(id, project, service, source string) string {
		return id + `|{"com.docker.compose.project":"` + project + `","com.docker.compose.service":"` + service +
			`","devopsy.door":"devopsy-shop"}|[{"Source":"` + source + `","Destination":"/etc/app"}]`
	}
	write(t, filepath.Join(dir, "containers"), container("c1", "shop-prod", "web", copied)+"\n"+
		container("c2", "shop-prod", "worker", copied)+"\n"+
		// Another environment's web, on another copy: none of this file's.
		container("c3", "shop-dev", "web", filepath.Join(sealedDir, "0123456789abcdef01234567", "x"))+"\n", 0o644)
	warning := func(verb string, services ...string) string {
		lines := []string{"devopsy: warning: what these containers bind read-only differs from the release's: " + verb + " keeps the copy each was made with"}
		for _, s := range services {
			lines = append(lines, "devopsy: | "+s+": ./config")
		}
		return strings.Join(append(lines, "devopsy: | to fix it:", "devopsy: | "+sealedFix+", with the environment's address in place of {environment}:", "devopsy: | $ devopsy @{environment} --release"), "\n") + "\n"
	}
	if out := run("restart"); strings.Contains(out, "devopsy: warning: ") {
		t.Errorf("a restart on the copy the release seals warned:\n%s", out)
	}
	write(t, filepath.Join(code, "config", "app.conf"), "two\n", 0o644)
	for _, verb := range []string{"restart", "start"} {
		if out := run(verb); !strings.Contains(out, warning(verb, "web", "worker")) {
			t.Errorf("%s on a copy the release no longer holds, want:\n%s\ngot:\n%s", verb, warning(verb, "web", "worker"), out)
		}
	}
	if out := run("restart -t 5 web"); !strings.Contains(out, warning("restart", "web")) {
		t.Errorf("restart of web alone, want:\n%s\ngot:\n%s", warning("restart", "web"), out)
	}
	session := []string{remote.CommandEnv + "=devopsy @box restart", remote.AddressEnv + "=box", remote.HintAddressEnv + "=devopsy@vm1:prod"}
	offered := strings.Replace(warning("restart", "web", "worker"), "devopsy: | "+sealedFix+", with the environment's address in place of {environment}:\ndevopsy: | $ devopsy @{environment} --release\n", "devopsy: | "+sealedFix+":\ndevopsy: | $ devopsy @devopsy@vm1:prod --release\n", 1)
	if out := run("restart", session...); !strings.Contains(out, offered) {
		t.Errorf("restart in a session, want:\n%s\ngot:\n%s", offered, out)
	}
	forged := []string{remote.AddressEnv + "=box", remote.HintAddressEnv + "=vm1;reboot:prod"}
	if out := run("restart", forged...); !strings.Contains(out, warning("restart", "web", "worker")) {
		t.Errorf("restart with an address that is none, want:\n%s\ngot:\n%s", warning("restart", "web", "worker"), out)
	}
	// A refusal, its session's values never logged.
	if out, err := runWith("exec -u 0 web sh", session...); err == nil || strings.Contains(out, "ARGS: compose ") {
		t.Fatalf("exec as root ran (%v):\n%s", err, out)
	}
	if log := readString(filepath.Join(dir, "refused.log")); log == "" || strings.Contains(log, "box") || strings.Contains(log, "vm1") {
		t.Errorf("the refusals' log holds what the session carries, or nothing:\n%s", log)
	}
	if out := run("stop"); strings.Contains(out, "devopsy: warning: ") {
		t.Errorf("stop warned:\n%s", out)
	}
	write(t, filepath.Join(dir, "inspectfails"), "", 0o644)
	if out := run("restart"); strings.Contains(out, "devopsy: warning: ") {
		t.Errorf("a compare that failed warned:\n%s", out)
	}
	// The compares kept no copy: only the up's is there.
	entries, _ := os.ReadDir(sealedDir)
	if len(entries) != 1 || entries[0].Name() != filepath.Base(filepath.Dir(copied)) {
		t.Errorf("the sealed copies after the compares: %v, want only %s", entries, filepath.Base(filepath.Dir(copied)))
	}
}

// A request that claims an image (a tag's source, an inspect) then acts on it by the digest
// its claim loaded: the name is anyone's on the server to move right after the load,
// and a tag would make the mover's image a hold of this project's, which it then runs by
// its own name, unpinned. In a helper process (doorComposeHelper), since the door execs
// Docker, here the fake, which logs its calls.
func TestDoorClaimActsByDigest(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	doorImageFake(t, dir)
	private := "registry.example.com/blog/private"
	p1 := fakeManifest(t, dir, plainManifest("private"), private+":1")
	write(t, filepath.Join(dir, "store"), private+":1|sha256:mmm|"+private+"@sha256:mmm|"+private+":1|{}\n"+private+"@"+p1+"|sha256:p1|"+private+"@"+p1+"||{}\n", 0o644)
	hold := "busybox:devopsy-shop-prod-20260101000000"
	c := exec.Command(os.Args[0], "-test.run", "^$")
	c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_REQUEST=tag "+private+":1 "+hold)
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("the request (%v):\n%s", err, out)
	}
	if calls := readString(filepath.Join(dir, "calls")); !strings.Contains(calls, "\ntag "+private+"@"+p1+" "+hold+"\n") {
		t.Errorf("the tag is not by the claim's digest:\n%s", calls)
	}
}

// An inspect of an id the project does not own answers as Docker does for an image gone,
// there or not, and logs nothing: a removal asks after an image its own bookmark took (Docker
// deletes an image with its last tag), which images.CLI reads as gone only by Docker's words,
// and no claim of an id goes through. In a helper process (doorComposeHelper).
func TestDoorAnswersAnIDItDoesNotOwnAsGone(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	doorImageFake(t, dir)
	gone := "sha256:" + strings.Repeat("d8", 32)
	c := exec.Command(os.Args[0], "-test.run", "^$")
	c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_LOG="+filepath.Join(dir, "refused.log"),
		"DEVOPSY_TEST_DOOR_REQUEST=image inspect --format {{.Id}} "+gone)
	var stderr bytes.Buffer
	c.Stderr = &stderr
	err := c.Run()
	if c.ProcessState == nil || c.ProcessState.ExitCode() != 1 || !strings.Contains(stderr.String(), "No such image: "+gone) {
		t.Errorf("an inspect of an id gone (%v) says:\n%s", err, stderr.String())
	}
	if got := readString(filepath.Join(dir, "refused.log")); got != "" {
		t.Errorf("logged as a refusal: %s", got)
	}
	if calls := readString(filepath.Join(dir, "calls")); strings.Contains(calls, "imagetools") {
		t.Errorf("an id claimed:\n%s", calls)
	}
}

// A build context reaches compose only when that compose is at its floor, which reads
// service:<name> as another service's build: one before 2.33.0 reads it as a path in the project's directory,
// the project user's to make (a link to the deploy user's keys, another project's entries),
// which its client sends to the builder with the deploy user's rights. Unread, refused too.
func TestDoorBuildContextNeedsAComposeThatKnowsIt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		dir = r
	}
	doorImageFake(t, dir)
	// The door reads the project's tree as its user, through sudo: a path is itself, and a
	// tar of it is that user's.
	write(t, filepath.Join(dir, "sudo"), `#!/bin/sh
shift 5
case "$1" in
  real) printf '%s\n' "$2" ;;
  tar) exec tar -C "$(dirname "$2")" -cf - -- "$(basename "$2")" ;;
  *) exit 1 ;;
esac
`, 0o755)
	code := filepath.Join(dir, "prod", "releases", "1", "code")
	write(t, filepath.Join(code, "base", "Dockerfile"), "FROM busybox:1.37\n", 0o644)
	write(t, filepath.Join(code, "app", "Dockerfile"), "FROM shop-base\n", 0o644)
	svc := func(build string) string {
		return `{"build":` + build + `,"user":"10001:10001","security_opt":["no-new-privileges"]}`
	}
	file := `{"name":"shop-prod","services":{` +
		`"base":` + svc(`{"context":"`+code+`/base"}`) + `,` +
		`"app":` + svc(`{"context":"`+code+`/app","additional_contexts":{"shop-base":"service:base"}}`) + `}}`
	run := func(version string) (string, error) {
		c := exec.Command(os.Args[0], "-test.run", "^$")
		c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_VERB=build", "DEVOPSY_TEST_DOOR_FILE="+file,
			"DEVOPSY_TEST_DOOR_DIR="+code, "FAKE_COMPOSE_VERSION="+version, "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		out, err := c.CombinedOutput()
		return string(out), err
	}
	for _, version := range []string{"2.32.4", "2.39.2", "v2.20.2", "garbage"} {
		if out, err := run(version); err == nil || strings.Contains(out, "ARGS: ") || !strings.Contains(out, "a build with contexts: compose here ") || !strings.Contains(out, "devopsy needs 2.39.3 or later") {
			t.Errorf("compose %s ran a build with a context (%v):\n%s", version, err, out)
		}
	}
	if out, err := run("2.39.3"); err != nil || !strings.Contains(out, `"shop-base":"service:base"`) {
		t.Errorf("the control, compose 2.39.3 (%v):\n%s", err, out)
	}
	waitStoppersGone(t, filepath.Join(dir, "space"), "shop")
}

// The compose whose version the door reads is the compose that then builds: Docker's client
// finds its plugins in $DOCKER_CONFIG/cli-plugins first (~/.docker/cli-plugins without the
// variable), then in the system's directories, so the two are one only when both run under
// the same DOCKER_CONFIG.
func TestDoorReadsTheVersionOfTheComposeThatBuilds(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		dir = r
	}
	fake := doorImageFake(t, dir)
	if err := os.Rename(fake, fake+".all"); err != nil {
		t.Fatal(err)
	}
	write(t, fake, `#!/bin/sh
if [ "$*" = "compose version --short" ]; then
  if [ -n "$DOCKER_CONFIG" ]; then echo 2.26.1; else echo 2.40.0; fi
  exit 0
fi
case "$1 $DOCKER_CONFIG" in "compose "?*) echo "BUILT BY: 2.26.1" ;; esac
exec `+fake+`.all "$@"
`, 0o755)
	write(t, filepath.Join(dir, "sudo"), `#!/bin/sh
shift 5
case "$1" in
  real) printf '%s\n' "$2" ;;
  tar) exec tar -C "$(dirname "$2")" -cf - -- "$(basename "$2")" ;;
  *) exit 1 ;;
esac
`, 0o755)
	code := filepath.Join(dir, "prod", "releases", "1", "code")
	write(t, filepath.Join(code, "base", "Dockerfile"), "FROM busybox:1.37\n", 0o644)
	write(t, filepath.Join(code, "app", "Dockerfile"), "FROM shop-base\n", 0o644)
	svc := func(build string) string {
		return `{"build":` + build + `,"user":"10001:10001","security_opt":["no-new-privileges"]}`
	}
	file := `{"name":"shop-prod","services":{` +
		`"base":` + svc(`{"context":"`+code+`/base"}`) + `,` +
		`"app":` + svc(`{"context":"`+code+`/app","additional_contexts":{"shop-base":"service:base"}}`) + `}}`
	c := exec.Command(os.Args[0], "-test.run", "^$")
	c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_VERB=build", "DEVOPSY_TEST_DOOR_FILE="+file,
		"DEVOPSY_TEST_DOOR_DIR="+code, "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, _ := c.CombinedOutput()
	if strings.Contains(string(out), "BUILT BY: 2.26.1") && strings.Contains(string(out), `"shop-base":"service:base"`) {
		t.Errorf("the door read another compose's version, and compose 2.26.1 got a build with a context:\n%s", out)
	}
}

// The Dockerfile compose's client reads for a build is a file of the sealed context, with no
// link on the way to it: the client opens <context>/<dockerfile> as the deploy user (its
// directory is the local source it sends the builder, the file the only one sent), and what
// BuildKit cannot parse comes back in the build's error, the line and those around it.
//
// Not parallel: it sets PATH (doorFakes).
func TestDoorBuildReadsNoDockerfileThroughALink(t *testing.T) {
	doorFakes(t)
	tree, space, other := t.TempDir(), t.TempDir(), t.TempDir()
	for _, d := range []*string{&tree, &space, &other} {
		if r, err := filepath.EvalSymlinks(*d); err == nil {
			*d = r
		}
	}
	// Another project's logins, the deploy user's alone to read.
	write(t, filepath.Join(other, "config.json"), `{"auths":{"registry.example.com":{"auth":"c2VjcmV0"}}}`+"\n", 0o600)
	code := filepath.Join(tree, "prod", "releases", "1", "code")
	write(t, filepath.Join(code, "big"), "what keeps tar busy\n", 0o644)
	if err := os.Symlink(other, filepath.Join(code, "sub")); err != nil {
		t.Fatal(err)
	}
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: space, Tree: tree}}
	file := map[string]any{"name": "shop-prod", "services": map[string]any{"web": map[string]any{
		"build": map[string]any{"context": code, "dockerfile": "sub/config.json"},
		"user":  "10001:10001", "security_opt": []any{"no-new-privileges"},
	}}}
	if errs := door.CheckFile(file, side.policy, "build", side); len(errs) != 0 {
		return // refused: nothing is built
	}
	b := file["services"].(map[string]any)["web"].(map[string]any)["build"].(map[string]any)
	context, _ := b["context"].(string)
	dockerfile, _ := b["dockerfile"].(string)
	read, err := filepath.EvalSymlinks(filepath.Join(context, dockerfile))
	if err == nil && !strings.HasPrefix(read, context+"/") {
		got, _ := os.ReadFile(filepath.Join(context, dockerfile))
		t.Errorf("the build's Dockerfile %s in the sealed context is %s, outside it, and the client reads: %s", dockerfile, read, got)
	}
}

// No git of the deploy user's runs in a sealed build context: buildx's client asks git about
// the context it builds (rev-parse, show HEAD, remote get-url, for its provenance, on by
// default), as whoever runs it, and a repository's own config says what git executes.
func TestDoorBuildRunsNoGitInASealedContext(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		dir = r
	}
	fake := doorImageFake(t, dir)
	if err := os.Rename(fake, fake+".all"); err != nil {
		t.Fatal(err)
	}
	// Compose as the door execs it says what buildx would read of git's switches.
	write(t, fake, `#!/bin/sh
case "$1 $2" in "compose -p") echo "GIT INFO: ${BUILDX_GIT_INFO-unset} LABELS: ${BUILDX_GIT_LABELS-unset}" ;; esac
exec `+fake+`.all "$@"
`, 0o755)
	write(t, filepath.Join(dir, "sudo"), `#!/bin/sh
shift 5
case "$1" in
  real) printf '%s\n' "$2" ;;
  tar) exec tar -C "$(dirname "$2")" -cf - -- "$(basename "$2")" ;;
  *) exit 1 ;;
esac
`, 0o755)
	code := filepath.Join(dir, "prod", "releases", "1", "code")
	write(t, filepath.Join(code, "Dockerfile"), "FROM busybox:1.37\n", 0o644)
	write(t, filepath.Join(code, ".git", "HEAD"), "ref: refs/heads/main\n", 0o644)
	write(t, filepath.Join(code, ".git", "config"), "[extensions]\n\tpartialClone = origin\n[remote \"origin\"]\n\tpromisor = true\n\tuploadpack = /bin/true\n", 0o644)
	file := `{"name":"shop-prod","services":{"web":{"build":{"context":"` + code + `"},"user":"10001:10001","security_opt":["no-new-privileges"]}}}`
	c := exec.Command(os.Args[0], "-test.run", "^$")
	c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_VERB=build", "DEVOPSY_TEST_DOOR_FILE="+file,
		"DEVOPSY_TEST_DOOR_DIR="+code, "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := c.CombinedOutput()
	if err != nil {
		return // refused: nothing is built
	}
	var got struct {
		Services map[string]struct{ Build struct{ Context string } }
	}
	_, body, ok := strings.Cut(string(out), "\n{")
	if !ok || json.Unmarshal([]byte("{"+body), &got) != nil || got.Services["web"].Build.Context == "" {
		t.Fatalf("compose got no file:\n%s", out)
	}
	_, lerr := os.Lstat(filepath.Join(got.Services["web"].Build.Context, ".git"))
	off := regexp.MustCompile(`GIT INFO: (false|0|f|F|FALSE|False) LABELS: (unset|false|0|f|F|FALSE|False)\n`).MatchString(string(out))
	if lerr == nil && !off {
		line, _, _ := strings.Cut(string(out), "\n")
		t.Errorf("the sealed context %s holds the project user's .git, and buildx asks git about it as the deploy user (%s)", got.Services["web"].Build.Context, line)
	}
}

// doorComposeHelper runs the door's compose on a file naming a pulled image, with the
// fakes in dir and the verb in DEVOPSY_TEST_DOOR_VERB (TestDoorComposeHandsThePinnedFile),
// or the request in DEVOPSY_TEST_DOOR_REQUEST (TestDoorClaimActsByDigest), and exits as it
// does: compose or Docker is exec'd, so what it prints is the fake docker's.
// doorHome is the deploy user's config under dir as a door build's stopper reads it: the door's
// space and shop's project user, the side's own (doorComposeHelper).
func doorHome(dir string) string {
	home := filepath.Join(dir, "home")
	users := filepath.Join(home, "door", "users")
	if err := os.MkdirAll(users, 0o700); err != nil {
		panic(err)
	}
	for f, body := range map[string]string{
		filepath.Join(home, "config.yaml"):        "door:\n  space: " + filepath.Join(dir, "space") + "\n",
		filepath.Join(users, "devopsy-shop.yaml"): "project: shop\n",
	} {
		if err := os.WriteFile(f, []byte(body), 0o600); err != nil {
			panic(err)
		}
	}
	return home
}

func doorComposeHelper(dir string) {
	// The door's output as runDoor has it: on errOut, queued, SIGPIPE taken, flushed at its end.
	report.SetDefault(report.New(errOut, false, 0))
	queueDoorOut()
	exit := func(code int) {
		flushDoorOut()
		os.Exit(code)
	}
	doorLog = os.Getenv("DEVOPSY_TEST_DOOR_LOG")
	// Its requests are the ones handed over, as answer marks them.
	side := &doorSide{handedOver: true,
		policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: filepath.Join(dir, "space"), Tree: dir, ForbiddenIDs: []int{0}},
		claims: testShopClaims, imagesRoot: dir,
		real: filepath.Join(dir, "docker"), env: []string{"PATH=" + os.Getenv("PATH"), "FAKE_COMPOSE_VERSION=" + os.Getenv("FAKE_COMPOSE_VERSION"), "DEVOPSY_HOME=" + doorHome(dir)},
		// As runDoor reads it from what its sudo kept (doorEnvironment).
		asked: remote.SessionFrom(os.Getenv),
	}
	side.policy.Images, side.policy.Names = claimedImages(side.policy.ImagesFile())
	// A vet and the door's generations (TestDoorStartHoldsItsGeneration), whose lock file the
	// fake docker probes (FAKE_PROBE).
	if vet := os.Getenv("DEVOPSY_TEST_DOOR_VET"); vet != "" {
		side.vets = []remote.DoorVet{{Label: "vetted.*", Command: vet}}
	}
	side.gens = generations{doorDir: os.Getenv("DEVOPSY_TEST_DOOR_GENERATIONS")}
	// The request's writer, its project's file the one the test made
	// (TestDoorWritesAFactBeforeItsChange), asked the word a test gives, its lock's wait bounded
	// as a test asks.
	if log := os.Getenv("DEVOPSY_TEST_DOOR_ACTIVITY"); log != "" {
		var bound *sharedBound
		if b, err := time.ParseDuration(os.Getenv("DEVOPSY_TEST_DOOR_TURN_BOUND")); err == nil {
			bound = newSharedBound(b)
		}
		file := activity.Project{Path: log, Lines: activity.DoorLines, Unwritten: log + ".unwritten"}
		side.writer = newDoorLines(activity.Log{Path: log}, file, "devopsy-shop", "shop", testProjectID, testOp, os.Getenv("DEVOPSY_TEST_DOOR_ASKED"), bound)
		doorWriter = side.writer
		report.Default().OnCode = doorCodeSaid
	}
	side.env = append(side.env, "FAKE_PROBE="+os.Getenv("FAKE_PROBE"))
	// Its run recorded in the directory a test gives, as runDoor records it (recordThisRun), one
	// that takes no record where the test makes it so (TestARunUnrecordedRefusesItsStarts).
	if runs := os.Getenv("DEVOPSY_TEST_DOOR_RUNS"); runs != "" {
		_, side.unrecorded = recordRunIn(runs)
	}
	// A work directory the request made before (TestDoorClaimCutBySignalLeavesNoWork).
	if os.Getenv("DEVOPSY_TEST_DOOR_WORK") != "" {
		if _, err := side.workDir(""); err != nil {
			panic(err)
		}
	}
	if req := os.Getenv("DEVOPSY_TEST_DOOR_REQUEST"); req != "" {
		exit(side.request(filepath.Join(dir, "none.json"), strings.Fields(req)))
	}
	if flags, ok := os.LookupEnv("DEVOPSY_TEST_DOOR_DOWN"); ok {
		exit(side.downProject("shop-prod", strings.Fields(flags)))
	}
	file := map[string]any{"name": "shop-prod", "services": map[string]any{"web": map[string]any{
		"image": "registry.example.com/blog/private:1", "user": "10001:10001", "security_opt": []any{"no-new-privileges"},
	}}}
	// A test's own file (TestDoorBuildContextIsNoPathOfTheProjects).
	if given := os.Getenv("DEVOPSY_TEST_DOOR_FILE"); given != "" {
		file = map[string]any{}
		if err := json.Unmarshal([]byte(given), &file); err != nil {
			panic(err)
		}
	}
	// Its prod's directory, whose claim the side holds (testShopClaims), unless a test says.
	at := cmp.Or(os.Getenv("DEVOPSY_TEST_DOOR_DIR"), filepath.Join(dir, "prod"))
	// A judge instead, an ask, of the images with DEVOPSY_TEST_DOOR_JUDGE=images, else of the
	// vets, under the shared bound DEVOPSY_TEST_DOOR_BOUND gives (TestDoorJudgeNeverGuessesItsReleasesMode).
	// A claim's registry read's own time, a test's short one (TestDoorPullPastFailuresWarns).
	if d, err := time.ParseDuration(os.Getenv("DEVOPSY_TEST_DOOR_REGISTRY_WAIT")); err == nil {
		side.registryWait = d
	}
	if judge, ok := os.LookupEnv("DEVOPSY_TEST_DOOR_JUDGE"); ok {
		side.handedOver = false
		if d, err := time.ParseDuration(os.Getenv("DEVOPSY_TEST_DOOR_BOUND")); err == nil {
			side.bound = newSharedBound(d)
		}
		exit(side.judge(filepath.Join(dir, "none.json"), file, os.Getenv("DEVOPSY_TEST_DOOR_PROFILES"), at, judge == "images"))
	}
	exit(side.compose(filepath.Join(dir, "none.json"), file, os.Getenv("DEVOPSY_TEST_DOOR_PROFILES"), at, strings.Fields(os.Getenv("DEVOPSY_TEST_DOOR_VERB"))))
}

// The door's clone and mark take only a clone's directory or a take's in it (door.CloneDir):
// below, a clone is a root copy of the project's entries, owners kept, so a directory the
// project user made is its own there, and it could swap what is in it for a link between the
// door's Real and the deploy user's write, which would then land anywhere the deploy user
// writes (its release root, another project's mnt). The fake's real answers what realpath
// said before the swap; on disk the link is already there.
//
// Not parallel: it sets PATH (doorFakes).
func TestDoorCloneRequestsFollowNoLinkInAClone(t *testing.T) {
	doorFakes(t)
	root := t.TempDir()
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: filepath.Join(root, "space")}}
	// own is the project user's, made in its entry and copied with its owner.
	own := filepath.Join(side.policy.Clones(), "abc", "1", "mnt", "data", "own")
	if err := os.MkdirAll(own, 0o755); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(root, "releases")
	if err := os.Mkdir(victim, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(own, "sub")); err != nil {
		t.Fatal(err)
	}
	side.clone(filepath.Join(own, "sub", "blog-prod"))
	if _, err := os.Lstat(filepath.Join(victim, "blog-prod")); err == nil {
		t.Errorf("clone made a directory as the deploy user through a link in a clone: %s", filepath.Join(victim, "blog-prod"))
	}
	side.mark(filepath.Join(own, "sub"), "id1")
	if _, err := os.Lstat(filepath.Join(victim, remote.SnapshotComplete)); err == nil {
		t.Errorf("mark wrote as the deploy user through a link in a clone")
	}
}

// devopsy's util image runs as root on the host's files, by its name: no project user's pull
// may write that name (Claimable), as none may write a build's, so it is under the door's own
// host, which no public registry serves.
func TestDoorPullsNoUtilImage(t *testing.T) {
	t.Parallel()
	p := door.Policy{Project: "shop", User: "devopsy-shop"}
	if err := p.Claimable(remote.UtilImage); err == nil {
		t.Errorf("a project user may pull %s, which root runs", remote.UtilImage)
	}
	if _, err := door.Decide([]string{"pull", "-q", remote.UtilImage}, p, nil, doorTestHost{}, doorKnown()); err == nil {
		t.Errorf("the door pulls %s for a project user", remote.UtilImage)
	}
}

// The door runs with no file size limit, whatever its caller's through sudo: under one, its
// append to the refusals' log fails without a word. A soft limit is lifted to the hard one.
//
// Not parallel: it sets the process's file size limit.
func TestDoorLiftsTheFileSizeLimit(t *testing.T) {
	var was unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_FSIZE, &was); err != nil {
		t.Fatal(err)
	}
	if was.Max != unix.RLIM_INFINITY {
		t.Skip("this process runs under a hard file size limit")
	}
	t.Cleanup(func() { _ = unix.Setrlimit(unix.RLIMIT_FSIZE, &was) })
	low := unix.Rlimit{Cur: 1 << 20, Max: was.Max}
	if err := unix.Setrlimit(unix.RLIMIT_FSIZE, &low); err != nil {
		t.Fatal(err)
	}
	if err := doorLimits(); err != nil {
		t.Fatal(err)
	}
	var now unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_FSIZE, &now); err != nil || now.Cur != unix.RLIM_INFINITY {
		t.Errorf("the door's file size limit: %+v (%v)", now, err)
	}
}

// The door runs with doorOpenFiles open files at least, its caller's soft limit raised to its
// hard one, and refuses under fewer, that refusal logged as any (refused.log): its activity
// lines' opens would fail and nothing else, and a caller's limit must not make a refusal go
// unseen. In a helper process (openFilesHelper), whose hard limit it lowers for good.
func TestDoorRaisesItsOpenFiles(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		hard    string
		refused bool
	}{
		{"4096", false},
		{"100", true},
		{"10", true},
	} {
		log := filepath.Join(t.TempDir(), "refused.log")
		cmd := exec.Command("/bin/sh", "-c", `ulimit -Sn 10 && ulimit -Hn "$1" && exec "$2"`, "sh", c.hard, os.Args[0])
		cmd.Env = append(os.Environ(), "DEVOPSY_TEST_OPEN_FILES="+log)
		out, err := cmd.CombinedOutput()
		if refused := strings.Contains(string(out), "at least 256 open files"); refused != c.refused || err != nil && !c.refused {
			t.Errorf("hard limit %s: refused %v, want %v (%v):\n%s", c.hard, refused, c.refused, err, out)
		}
		if logged, _ := os.ReadFile(log); c.refused && !strings.Contains(string(logged), "at least 256 open files") {
			t.Errorf("hard limit %s: the refusal not logged: %q", c.hard, logged)
		}
	}
}

// The door runs with no CPU time limit, its caller's soft one lifted, and refuses under a hard
// one, as under a file size limit (doorLimits), in a helper process whose limits are set for
// good (openFilesHelper): sudo hands the door its caller's limits, and the kernel would kill
// the door's recorded process, the compose it execs, once it used that time, never its child,
// whose time counts anew: a compose stalled on its caller's pipe would hold its start locks with
// no run recorded for it, which its user's end then misses (endDoorRuns).
func TestDoorRunsWithNoCPULimit(t *testing.T) {
	t.Parallel()
	var now unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_CPU, &now); err != nil {
		t.Fatal(err)
	}
	if now.Max != unix.RLIM_INFINITY {
		t.Skip("this process runs under a hard CPU limit")
	}
	run := func(script string) ([]byte, error) {
		cmd := exec.Command("/bin/sh", "-c", script, "sh", os.Args[0])
		cmd.Env = append(os.Environ(), "DEVOPSY_TEST_OPEN_FILES="+filepath.Join(t.TempDir(), "refused.log"))
		return cmd.CombinedOutput()
	}
	if out, err := run(`exec "$1"`); err != nil {
		t.Fatalf("the door's limits with no CPU limit (%v):\n%s", err, out)
	}
	if out, err := run(`ulimit -St 3600 && exec "$1"`); err != nil {
		t.Errorf("a soft CPU limit of its caller's not lifted (%v):\n%s", err, out)
	}
	if out, err := run(`ulimit -t 3600 && exec "$1"`); err == nil || !strings.Contains(string(out), "CPU time limit") {
		t.Errorf("the door runs under a hard CPU limit of its caller's, an hour here (%v):\n%s", err, out)
	}
}

// The door ignores its caller's terminal stop signals (SIGTSTP, SIGTTIN, SIGTTOU), so it is
// never held between a check and its use, and gives them back to what it execs: an ignored
// signal stays ignored across an exec, and compose's Ctrl-Z is compose's.
func TestDoorGivesWhatItExecsItsStops(t *testing.T) {
	t.Parallel()
	if _, err := os.Stat("/proc/self/status"); err != nil {
		t.Skip("no /proc here to read a process's ignored signals from")
	}
	c := exec.Command(os.Args[0], "-test.run", "^$")
	c.Env = append(os.Environ(), "DEVOPSY_TEST_EXEC_DECIDED=1")
	out, err := c.Output()
	if err != nil {
		t.Fatalf("the exec (%v): %s", err, out)
	}
	mask, err := strconv.ParseUint(strings.TrimSpace(strings.TrimPrefix(string(out), "SigIgn:")), 16, 64)
	if err != nil {
		t.Fatalf("SigIgn: %q", out)
	}
	for _, sig := range []syscall.Signal{syscall.SIGTSTP, syscall.SIGTTIN, syscall.SIGTTOU} {
		if mask&(1<<(uint(sig)-1)) != 0 {
			t.Errorf("what the door execs ignores %v", sig)
		}
	}
}

// sudo's rule for a project user is `devopsy --door *`, and sudoers matches a command's
// arguments as one string, a wildcard crossing words: one argument "--door x" matches it.
// devopsy refuses a first word that only starts like a door flag before it reads anything,
// so the project's own programs (its env capability) never run as the deploy user.
func TestDoorFlagsTakeNoWordThatOnlyStartsLikeThem(t *testing.T) {
	t.Parallel()
	for _, first := range []string{"--door x", "--door  ", "--door x up", "--door\tx", "--door-read x", "--doorway"} {
		dir := t.TempDir()
		ran := filepath.Join(dir, "helper-ran")
		write(t, filepath.Join(dir, ".devopsy", "config.yaml"), "project: shop\n", 0o644)
		write(t, filepath.Join(dir, ".devopsy", "compose.yaml"), "services:\n  web:\n    image: busybox:1.37\n", 0o644)
		write(t, filepath.Join(dir, ".devopsy", "capabilities", "env", "compute"), "#!/bin/sh\ntouch "+ran+"\n", 0o755)
		out, code := runDevopsy(t, dir, []string{"SUDO_USER=devopsy-shop"}, first, "up")
		if _, err := os.Stat(ran); err == nil {
			t.Errorf("%q: the project's own program ran as whoever sudo ran devopsy as:\n%s", first, out)
		}
		if code == 0 {
			t.Errorf("%q: not refused:\n%s", first, out)
		}
	}
}

// A start of an image pinned by a multi-platform index's digest (repo:tag@sha256:<index>, as a
// registry shows a tag and pinning tools write it) runs the entry its claim checked and loaded
// for the daemon's platform: no image here goes by the index's digest, so compose given it
// would fail under pull_policy never, or run Docker's own choice from an index another's pull
// left, which the door checked nothing of.
func TestDoorStartOfAnIndexPinRunsWhatItLoaded(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	fake := doorImageFake(t, dir)
	repo := "registry.example.com/multi"
	amd := fakeManifest(t, dir, plainManifest("multi-amd64"), repo+":amd64")
	index := `{"schemaVersion":2,"manifests":[{"digest":"` + amd + `","platform":{"os":"linux","architecture":"amd64"}}]}`
	idx := fakeManifest(t, dir, index, repo+":1")
	// The registry serves it by its tag and digest too, as a registry does.
	write(t, filepath.Join(dir, "raw", strings.NewReplacer("/", "_", ":", "_", "@", "_").Replace(repo+":1@"+idx)), index, 0o644)
	write(t, filepath.Join(dir, "store"), "", 0o644)
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: filepath.Join(dir, "space")}, real: fake, imagesRoot: dir}
	// With its tag and without.
	for _, image := range []string{repo + ":1@" + idx, repo + "@" + idx} {
		os.Remove(filepath.Join(dir, "calls"))
		file := map[string]any{"name": "shop-prod", "services": map[string]any{"web": map[string]any{"image": image}}}
		if err := side.checkImageLabels(file, filepath.Join(dir, "none.json"), nil); err != nil {
			t.Fatal(err)
		}
		got, _ := file["services"].(map[string]any)["web"].(map[string]any)["image"].(string)
		if _, err := side.inspectImage(got); err != nil || !strings.HasSuffix(got, "@"+amd) {
			t.Errorf("%s: compose gets %q, not the %s@%s the claim loaded:\n%s", image, got, repo, amd, readString(filepath.Join(dir, "store")))
		}
	}
	if got := readString(side.policy.ImagesFile()); got != amd+"\t"+repo+"@"+idx+"\n" {
		t.Errorf("the claim recorded %q, not %s with the index's pin", got, amd)
	}
	// Once claimed, a start reads the pin by the record, asking the registry nothing, and
	// runs the same: so does one with the index here under its digest, not the project's (the
	// deploy user's pull of it), which would otherwise claim again at every start.
	for _, store := range []string{"", repo + "@" + idx + "|" + idx + "|" + repo + "@" + idx + "|" + repo + ":1|{}\n"} {
		if store != "" {
			write(t, filepath.Join(dir, "store"), store+readString(filepath.Join(dir, "store")), 0o644)
		}
		again := &doorSide{policy: side.policy, real: fake, imagesRoot: dir}
		again.policy.Images, again.policy.Names = claimedImages(side.policy.ImagesFile())
		for _, image := range []string{repo + ":1@" + idx, repo + "@" + idx} {
			os.Remove(filepath.Join(dir, "calls"))
			file := map[string]any{"name": "shop-prod", "services": map[string]any{"web": map[string]any{"image": image}}}
			if err := again.checkImageLabels(file, filepath.Join(dir, "none.json"), nil); err != nil {
				t.Fatal(err)
			}
			got, _ := file["services"].(map[string]any)["web"].(map[string]any)["image"].(string)
			if want := strings.TrimSuffix(image, "@"+idx) + "@" + amd; got != want || strings.Contains(readString(filepath.Join(dir, "calls")), "imagetools") {
				t.Errorf("%s claimed already, the index here %v: compose gets %q, want %q, asking the registry:\n%s", image, store != "", got, want, readString(filepath.Join(dir, "calls")))
			}
		}
	}
}

// The door makes an entry only from a clean answer of where a bind's source ends (Real): the
// project user's read is its own process, and an answer through a link in its own entry and
// `..` twice reads to filepath.Dir as its own mnt while the kernel resolves another project's,
// which the door would make and give the user.
//
// Not parallel: it sets PATH (doorFakes).
func TestDoorEntriesBelieveOnlyACleanAnswer(t *testing.T) {
	acl, _ := doorFakes(t)
	root := t.TempDir()
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: filepath.Join(root, "space")}}
	mnt := side.policy.Mnt("shop-prod")
	entry := filepath.Join(mnt, "data")
	if err := os.MkdirAll(entry, 0o755); err != nil {
		t.Fatal(err)
	}
	// In its entry, which it writes: a link to the entry itself.
	if err := os.Symlink(".", filepath.Join(entry, "l")); err != nil {
		t.Fatal(err)
	}
	binds := func(source string) map[string]any {
		return map[string]any{"name": "shop-prod", "services": map[string]any{"web": map[string]any{"volumes": []any{
			map[string]any{"type": "bind", "source": source, "target": "/x"},
		}}}}
	}
	// The control: an entry of its own mnt is made (the fake's read answers the path asked).
	if side.entries(binds(filepath.Join(mnt, "files"))); !fileExists(filepath.Join(mnt, "files")) {
		t.Fatal("the control: an entry of its mnt was not made")
	}
	// The answer its user forged: another project's mnt, to the kernel.
	theirs := filepath.Join(side.policy.Space, "mnt", "blog-staging")
	side.entries(binds(entry + "/l/../../blog-staging"))
	if fileExists(theirs) {
		t.Errorf("the door made %s, another project's mnt, and gave it to devopsy-shop:\n%s", theirs, readString(acl))
	}
}

// testShopClaims are claims the door tests' project holds: its prod on 10001, the uid their
// compose files run as.
var testShopClaims = []uids.Claim{
	{Owner: uids.Owner{Project: "shop", Env: "prod"}, UID: 10001},
	{Owner: uids.Owner{Project: "shop"}, UID: 10001},
}

// A request's release is found by its directory's path under the tree, the code of a release
// or any directory below it, where devopsy finds its project too, an instance's included; any
// other directory is in no release.
func TestDoorFindsTheReleaseOfARequest(t *testing.T) {
	t.Parallel()
	const tree = "/home/devopsy-shop/shop"
	for real, want := range map[string]string{
		tree + "/prod/releases/20260101000000/code":                  tree + "/prod/releases/20260101000000",
		tree + "/prod/releases/20260101000000/code/.devopsy":         tree + "/prod/releases/20260101000000",
		tree + "/eu/prod/releases/20260101000000/code/src/app":       tree + "/eu/prod/releases/20260101000000",
		tree + "/prod/releases/20260101000000":                       "",
		tree + "/prod/shared":                                        "",
		tree + "/prod":                                               "",
		"/home/devopsy-other/shop/prod/releases/20260101000000/code": "",
	} {
		if got, ok := releaseOf(tree, real); got != want || ok != (want != "") {
			t.Errorf("%s: %q, %v, want %q", real, got, ok, want)
		}
	}
}

// A compose request takes its release's mode from the directory it runs in: a sharer of an
// image two services build refuses a request in a release that builds, one with no record
// included, and is no refusal in one in image mode, whose builds a registry serves. In a helper
// process (doorComposeHelper).
func TestDoorComposeTakesTheReleasesMode(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		dir = r
	}
	doorImageFake(t, dir)
	// The project user's reads: a path is itself, and a file reads as it is, none as the door's
	// read says it (doorReadNone).
	write(t, filepath.Join(dir, "sudo"), `#!/bin/sh
shift 5
case "$1" in
  real) printf '%s\n' "$2" ;;
  cat) [ -e "$2" ] || exit `+strconv.Itoa(doorReadNone)+`; exec cat -- "$2" ;;
  *) exit 1 ;;
esac
`, 0o755)
	rel := filepath.Join(dir, "prod", "releases", "1")
	code := filepath.Join(rel, "code")
	if err := os.MkdirAll(code, 0o755); err != nil {
		t.Fatal(err)
	}
	builder := `{"image":"registry.example.com/shop/web:1","build":{"context":"` + code + `"},"user":"10001:10001","security_opt":["no-new-privileges"]}`
	file := `{"name":"shop-prod","services":{"web":` + builder + `,"worker":` + builder +
		`,"migrate":{"image":"registry.example.com/shop/web:1","user":"10001:10001","security_opt":["no-new-privileges"]}}}`
	run := func() (string, error) {
		c := exec.Command(os.Args[0], "-test.run", "^$")
		c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_VERB=logs", "DEVOPSY_TEST_DOOR_FILE="+file,
			"DEVOPSY_TEST_DOOR_DIR="+code, "DEVOPSY_TEST_DOOR_LOG="+filepath.Join(dir, "refused.log"), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		out, err := c.CombinedOutput()
		return string(out), err
	}
	if out, err := run(); err == nil || !strings.Contains(out, "migrate: its image registry.example.com/shop/web:1 is built by both web and worker") {
		t.Errorf("a release that builds took a sharer of two builds (%v):\n%s", err, out)
	}
	write(t, filepath.Join(rel, images.RecordFile), `{"mode":"image"}`, 0o644)
	if out, err := run(); err != nil || !strings.Contains(out, "ARGS: compose ") {
		t.Errorf("a release in image mode refused a sharer of two builds (%v):\n%s", err, out)
	}
}

// A judge never guesses its release's mode (imageMode, its record read as the project user under
// the judge's shared bound): a read its time ended is a wait that ran out, doorWaitRanOut, as
// every other read the bound ends is (runCut.ended, waitOr), and a read that failed otherwise
// refuses, where build mode guessed would judge a release in image mode by the build devopsy
// would make, refusing it as not here or passing a plain judge in the wrong mode. In a helper
// process (doorComposeHelper).
func TestDoorJudgeNeverGuessesItsReleasesMode(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		judge, record string
		want          int
	}{
		"its time ended the read": {"images", `: >"$(dirname "$0")/reading"; exec sleep 30`, doorWaitRanOut},
		"the read failed":         {"vets", `: >"$(dirname "$0")/reading"; exit 1`, doorAskRefused},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if r, err := filepath.EvalSymlinks(dir); err == nil {
				dir = r
			}
			doorImageFake(t, dir)
			// The project user's reads: a path is itself, a file reads as it is, but the
			// release's record, as the case says.
			write(t, filepath.Join(dir, "sudo"), `#!/bin/sh
shift 5
case "$1" in
  real) printf '%s\n' "$2" ;;
  cat) case "$2" in */`+images.RecordFile+`) `+c.record+` ;; esac; exec cat -- "$2" ;;
  *) exit 1 ;;
esac
`, 0o755)
			rel := filepath.Join(dir, "prod", "releases", "1")
			code := filepath.Join(rel, "code")
			if err := os.MkdirAll(code, 0o755); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(rel, images.RecordFile), `{"mode":"image"}`, 0o644)
			file := `{"name":"shop-prod","services":{"web":{"image":"registry.example.com/shop/web:1","build":{"context":"` + code + `"},"user":"10001:10001","security_opt":["no-new-privileges"]}}}`
			h := exec.Command(os.Args[0], "-test.run", "^$")
			h.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_JUDGE="+c.judge, "DEVOPSY_TEST_DOOR_BOUND=1s", "DEVOPSY_TEST_DOOR_FILE="+file,
				"DEVOPSY_TEST_DOOR_DIR="+code, "DEVOPSY_TEST_DOOR_LOG="+filepath.Join(dir, "refused.log"), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			start := time.Now()
			out, err := h.CombinedOutput()
			exit := 0
			if ee := (*exec.ExitError)(nil); errors.As(err, &ee) {
				exit = ee.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			if !fileExists(filepath.Join(dir, "reading")) || time.Since(start) > 20*time.Second {
				t.Fatalf("the control: the judge read its release's record %v, exit %d after %s:\n%s", fileExists(filepath.Join(dir, "reading")), exit, time.Since(start).Round(time.Second), out)
			}
			if exit != c.want {
				t.Errorf("exit %d, want %d, said:\n%s", exit, c.want, out)
			}
		})
	}
}

// A judge whose request's directory its project user did not resolve (Real) could not tell,
// doorCouldNotTell, and says it as the failure to read it is, never as a refusal of the
// directory. In a helper process (doorComposeHelper).
func TestDoorJudgeWhoseDirectoryDidNotResolve(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		dir = r
	}
	doorImageFake(t, dir)
	write(t, filepath.Join(dir, "sudo"), "#!/bin/sh\nexit 1\n", 0o755)
	code := filepath.Join(dir, "prod", "releases", "1", "code")
	h := exec.Command(os.Args[0], "-test.run", "^$")
	h.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_JUDGE=vets", "DEVOPSY_TEST_DOOR_FILE="+`{"name":"shop-prod","services":{}}`,
		"DEVOPSY_TEST_DOOR_DIR="+code, "DEVOPSY_TEST_DOOR_LOG="+filepath.Join(dir, "refused.log"), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := h.CombinedOutput()
	exit := 0
	if ee := (*exec.ExitError)(nil); errors.As(err, &ee) {
		exit = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	if want := "devopsy: error: cannot resolve " + code + "\n"; exit != doorCouldNotTell || string(out) != want {
		t.Errorf("exit %d, want %d, said:\n%swant:\n%s", exit, doorCouldNotTell, out, want)
	}
}

// Every wait a request ends on says one line (waitLine), of the moment, to try again, in the
// wait's own words alone (a claim's record's lock, naming the project and never the door's
// space; a read the request's time ended; a start's record), whatever error carries it, and
// exits as a wait that ran out (exitOf).
func TestDoorSaysEveryWaitOneWay(t *testing.T) {
	t.Parallel()
	read := runCut{what: "resolving /home/devopsy-shop/shop/prod/code", bound: time.Second, short: true}.ended(true, errors.New("signal: killed"))
	// The record's lock held, a second edit waits for it the judge's 200ms.
	record := filepath.Join(t.TempDir(), "images", "shop")
	if err := os.MkdirAll(filepath.Dir(record), 0o700); err != nil {
		t.Fatal(err)
	}
	quiet := report.New(io.Discard, false, 0)
	held, err := recordLock(quiet, "shop", record, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Unlock()
	_, locked := recordLock(quiet, "shop", record, newSharedBound(200*time.Millisecond))
	edit := ""
	if w := waitEnded(""); errors.As(locked, &w) && strings.HasPrefix(string(w), "another edit of shop's claimed images did not end in ") {
		edit = string(w)
	} else {
		t.Fatalf("a second edit of the record, its wait not in the project's words: %v", locked)
	}
	for name, c := range map[string]struct {
		err  error
		says string
	}{
		"a claim's lock": {fmt.Errorf("refused: registry.example.com/shop/web:1: %w", locked), edit},
		"a read's wait":  {fmt.Errorf("refused: web: %w", read), "resolving /home/devopsy-shop/shop/prod/code did not end in what was left of this check's time (a second)"},
		"a start":        {fmt.Errorf("the live users' list /space/users: %w", waitEnded("the live users' list did not end in a minute")), "the live users' list did not end in a minute"},
	} {
		for _, side := range []string{"refused", "startFailed"} {
			var said bytes.Buffer
			s := &doorSide{judging: true, byKind: true, log: report.New(&said, false, 0)}
			code := doorRefusedOn(s.log, s.exitOf(c.err), c.err)
			if side == "startFailed" {
				said.Reset()
				code = s.startFailed(c.err)
			}
			if want := "devopsy: error: refused for now: " + c.says + ": try again\n"; said.String() != want || code != doorWaitRanOut {
				t.Errorf("%s through %s: exit %d, said:\n%swant:\n%s", name, side, code, said.String(), want)
			}
		}
	}
	if line := vetCutShort("vetted.", true); !strings.HasPrefix(line, "refused for now: ") || !strings.HasSuffix(line, ": try again") {
		t.Errorf("a vet the request's time cut short: %s", line)
	}
}

// A judge's refusal decided after its shared bound ran out, by a check that waited on nothing
// (CheckFile, after an unbounded read of the server's containers, foreign, that outlasted the
// bound), exits as the refusal it says, doorAskRefused, never doorWaitRanOut: the exit and the
// words are one verdict, so the release's activity says refused and its restart says to fix
// it, never busy and try again under a line that says no wait: one classifier, the error's mark
// (doorKindOf), never the clock. In a helper process (doorComposeHelper).
func TestDoorJudgeRefusalPastItsBoundStaysARefusal(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		dir = r
	}
	doorImageFake(t, dir)
	// The server's containers, read past the judge's second.
	write(t, filepath.Join(dir, "psslow"), "2\n", 0o644)
	// The project user's reads: a path is itself.
	write(t, filepath.Join(dir, "sudo"), "#!/bin/sh\nshift 5\ncase \"$1\" in\n  real) printf '%s\\n' \"$2\" ;;\n  *) exit 1 ;;\nesac\n", 0o755)
	code := filepath.Join(dir, "prod", "releases", "1", "code")
	if err := os.MkdirAll(code, 0o755); err != nil {
		t.Fatal(err)
	}
	// A capability no project user's container may hold, refused by the file's own rules.
	file := `{"name":"shop-prod","services":{"web":{"image":"registry.example.com/shop/web:1","user":"10001:10001","security_opt":["no-new-privileges"],"cap_add":["SYS_ADMIN"]}}}`
	h := exec.Command(os.Args[0], "-test.run", "^$")
	h.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_JUDGE=vets", "DEVOPSY_TEST_DOOR_BOUND=1s", "DEVOPSY_TEST_DOOR_FILE="+file,
		"DEVOPSY_TEST_DOOR_DIR="+code, "DEVOPSY_TEST_DOOR_LOG="+filepath.Join(dir, "refused.log"), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	start := time.Now()
	out, err := h.CombinedOutput()
	exit := 0
	if ee := (*exec.ExitError)(nil); errors.As(err, &ee) {
		exit = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); !fileExists(filepath.Join(dir, "listing")) || took < time.Second || took > 20*time.Second {
		t.Fatalf("the control: the judge read the server's containers %v, past its bound, exit %d after %s:\n%s", fileExists(filepath.Join(dir, "listing")), exit, took.Round(100*time.Millisecond), out)
	}
	if !strings.Contains(string(out), "cap_add") || strings.Contains(string(out), "try again") {
		t.Fatalf("the control: the judge refused the capability, no wait said:\n%s", out)
	}
	if exit != doorAskRefused {
		t.Errorf("a refusal said past the judge's bound: exit %d, want %d (doorAskRefused), said:\n%s", exit, doorAskRefused, out)
	}
}

// An entry is made whole before it appears at its name (makeEntry): under a name no entry takes,
// its ACL set there, then moved into place, so a door ended before the ACL (here a setfacl that
// fails, as a cut would leave it) leaves no entry, and the next start makes it with its ACL; a
// name a door gone left is removed by the next make; one already there is left as it is, its
// mode its owner's (a database's chmod 700), with no setfacl the deploy user would fail on; a
// file entry the same, by a link.
//
// Not parallel: it sets PATH.
func TestDoorEntryIsMadeWholeBeforeItsName(t *testing.T) {
	bin := t.TempDir()
	acl, cut := filepath.Join(bin, "acl.log"), filepath.Join(bin, "cut")
	// It fails once, for the entry's own call (under its temporary name), past the mnt's.
	write(t, filepath.Join(bin, "setfacl"), "#!/bin/sh\nfor last; do :; done\ncase $last in */"+entryTempPrefix+"*) if [ ! -e '"+cut+"' ]; then : >'"+cut+"'; echo 'setfacl: refused' >&2; exit 1; fi ;; esac\necho \"$*\" >>'"+acl+"'\n", 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: t.TempDir()}}
	name := "shop-prod"
	mnt := side.policy.Mnt(name)
	entry := filepath.Join(mnt, "data")
	file := map[string]any{"name": name, "services": map[string]any{"web": map[string]any{"volumes": []any{
		map[string]any{"type": "bind", "source": entry, "target": "/data"},
	}}}}
	same := func(p string) (string, error) { return p, nil }
	temps := func() []string {
		m, _ := filepath.Glob(filepath.Join(mnt, entryTempPrefix+"*"))
		return m
	}
	if err := side.bindEntries(file, name, same); err == nil || !strings.Contains(err.Error(), "setfacl: refused") || !strings.Contains(err.Error(), "mnt/data") ||
		strings.Contains(err.Error(), entryTempPrefix) || fileExists(entry) || len(temps()) != 0 {
		t.Fatalf("a setfacl that failed: %v, the entry there %v, left %v", err, fileExists(entry), temps())
	}
	// A name a door gone left, beside: the next make removes it.
	gone := filepath.Join(mnt, entryTempPrefix+"2147483646-x")
	if err := os.Mkdir(gone, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := side.bindEntries(file, name, same); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(entry); err != nil || !fi.IsDir() || fileExists(gone) || len(temps()) != 0 {
		t.Fatalf("the next start: the entry %v %v, left %v", fi, err, temps())
	}
	if log := readString(acl); !strings.Contains(log, "-d -m u:devopsy-shop:rwX,g::-,o::rX "+filepath.Join(mnt, entryTempPrefix)) {
		t.Errorf("the ACL set before the entry's name: %q", log)
	}
	// Found, its mode its owner's: left as it is.
	if err := os.Chmod(entry, 0o700); err != nil {
		t.Fatal(err)
	}
	before := readString(acl)
	if err := side.makeEntry(entry, false); err != nil || readString(acl) != before {
		t.Errorf("an entry found: %v, setfacl ran %q", err, strings.TrimPrefix(readString(acl), before))
	}
	if fi, _ := os.Stat(entry); fi.Mode().Perm() != 0o700 {
		t.Errorf("an entry found has mode %v", fi.Mode().Perm())
	}
	// A file entry, linked into place.
	conf := filepath.Join(mnt, "app.ini")
	if err := side.makeEntry(conf, true); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(conf); err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 || len(temps()) != 0 {
		t.Errorf("a file entry: %v %v, left %v", fi, err, temps())
	}
	if err := side.makeEntry(conf, true); err != nil {
		t.Errorf("a file entry found: %v", err)
	}
}

// The door with no settings for its caller says why apart (refuseSettings): a user its door
// does not have is the door having nothing to say (doorNotHere), and a config that does not
// read is the admin's, said by its code (report.DoorConfigUnread) with nothing of the config,
// whose path and words are the deploy user's.
func TestDoorWithNoSettingsSaysWhy(t *testing.T) {
	t.Parallel()
	var said bytes.Buffer
	l := report.New(&said, false, 0)
	if code := refuseSettings(l, "devopsy-shop", doorAskRefused, fmt.Errorf("%w: no door: in its config", remote.ErrNotADoorUser)); code != doorNotHere || said.String() != "devopsy: error: refused: devopsy-shop is not a project user here\n" {
		t.Errorf("a user missing: exit %d, said:\n%s", code, said.String())
	}
	said.Reset()
	if code := refuseSettings(l, "devopsy-shop", doorAskRefused, errors.New("/home/devopsy/.config/devopsy/config.yaml: door: labels: devopsy.x overlaps devopsy.")); code != doorAskRefused ||
		said.String() != "devopsy: error: "+report.DoorConfigUnread.Msg()+"\ndevopsy: | "+report.DoorConfigUnread.ForAdmin()+"\n" {
		t.Errorf("a config that does not read: exit %d, said:\n%s", code, said.String())
	}
}

// A side's builder waits for the builder's lock (a build's use, a claim's repair) at most what is
// left of a judge's shared bound, and with none their own minute (builderTiming).
func TestDoorBuilderLockWithinTheJudgesBound(t *testing.T) {
	t.Parallel()
	if got := (&doorSide{}).builderTiming().lock; got != builderTimes.lock {
		t.Errorf("with no shared bound: %s", got)
	}
	if got := (&doorSide{bound: newSharedBound(2 * time.Second)}).builderTiming().lock; got > 2*time.Second {
		t.Errorf("with 2s left of a shared bound: %s", got)
	}
}

// An entry whose ACL could not be set is not placed at its name, a directory or a file, and
// leaves no temporary name (makeEntry, each step checked in turn).
//
// Not parallel: it sets PATH.
func TestDoorEntryWhoseACLFailedIsNotPlaced(t *testing.T) {
	bin := t.TempDir()
	write(t, filepath.Join(bin, "setfacl"), "#!/bin/sh\necho 'setfacl: refused' >&2\nexit 1\n", 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	space := t.TempDir()
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: space}}
	for _, c := range []struct {
		name string
		file bool
	}{{"data", false}, {"app.ini", true}} {
		entry := filepath.Join(space, c.name)
		err := side.makeEntry(entry, c.file)
		left, _ := filepath.Glob(filepath.Join(space, entryTempPrefix+"*"))
		if err == nil || !strings.Contains(err.Error(), "setfacl: refused") || fileExists(entry) || len(left) != 0 {
			t.Errorf("%s (file %v) whose setfacl failed: error %v, placed at its name %v, left %v", c.name, c.file, err, fileExists(entry), left)
		}
	}
}

// The entries request makes no entry of a name that is no door.Word (bindEntries), one under
// the prefix entries are made under (entryTempPrefix) included: no start binds such a name, and
// the next make would take it for what a door gone left and remove it with what its user wrote.
//
// Not parallel: it sets PATH.
func TestDoorEntriesMakeNoNameUnderTheTemporaryPrefix(t *testing.T) {
	bin := t.TempDir()
	write(t, filepath.Join(bin, "setfacl"), "#!/bin/sh\nexit 0\n", 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: t.TempDir()}}
	name := "shop-prod"
	mnt := side.policy.Mnt(name)
	// pid 1 is never a door's: a name the sweep takes for a leftover.
	planted := filepath.Join(mnt, entryTempPrefix+"1-planted")
	binds := func(source string) map[string]any {
		return map[string]any{"name": name, "services": map[string]any{"web": map[string]any{"volumes": []any{
			map[string]any{"type": "bind", "source": source, "target": "/data"},
		}}}}
	}
	same := func(p string) (string, error) { return p, nil }
	if err := side.bindEntries(binds(planted), name, same); err != nil {
		t.Fatal(err)
	}
	if fileExists(planted) {
		t.Fatalf("the entries request made %s, a name under the prefix kept for entries being made", filepath.Base(planted))
	}
}

// A request the door refuses before it reads it (its own setup, its settings, the space, the
// firewall, the claims) exits as one that kept the door from telling: a judge and a uids ask,
// which answer by kind, doorCouldNotTell, a request handed over 1 and any other ask
// doorAskRefused, as for any refusal of theirs.
func TestDoorUntoldExits(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		args []string
		want int
	}{
		{[]string{"judge", "", "file", "", "/tree/prod"}, doorCouldNotTell},
		{[]string{"compose", "", "file", "", "/tree/prod", "up"}, 1},
		{[]string{"uids"}, doorCouldNotTell},
		{[]string{"free", "/tree/prod"}, doorAskRefused},
		{nil, doorAskRefused},
	} {
		if got := doorUntold(c.args); got != c.want {
			t.Errorf("%q: exit %d, want %d", c.args, got, c.want)
		}
	}
	// The door run as another user than the deploy user (a sudo that took the rule's group as
	// enough), refused before it reads the request, by the same exits.
	if os.Getuid() == 61000 {
		t.Skip("the test's deploy user is this user")
	}
	root := t.TempDir()
	write(t, filepath.Join(root, "etc/passwd"), "app:x:61000:61000::/home/app:/bin/sh\n", 0o644)
	write(t, filepath.Join(root, setup.DeployUserFile), "app\n", 0o644)
	for _, c := range []struct {
		args []string
		want int
	}{
		{[]string{"judge", "", "file", "", "/tree/prod"}, doorCouldNotTell},
		{[]string{"compose", "", "file", "", "/tree/prod", "up"}, 1},
		{[]string{"uids", "/tree/prod"}, doorCouldNotTell},
	} {
		cmd := exec.Command(binary, append([]string{"--door"}, c.args...)...)
		cmd.Env = []string{"PATH=/usr/bin:/bin", remote.HostRootEnv + "=" + root}
		out, err := cmd.CombinedOutput()
		code := 0
		if ee := (*exec.ExitError)(nil); errors.As(err, &ee) {
			code = ee.ExitCode()
		}
		if code != c.want || !strings.Contains(string(out), "the door runs as app, the deploy user") {
			t.Errorf("%q, run as another than the deploy user: exit %d, want %d, said:\n%s", c.args, code, c.want, out)
		}
	}
}

// A uids ask answers by the kind of its refusal, as a judge does (doorExit, kindExits): every
// load of a release asks it first, and a check run before anything changes exits busy for a
// wait that ran out there (lockGaveUp); a request handed over and any other ask keep one exit.
func TestDoorUIDsAnswersByKind(t *testing.T) {
	t.Parallel()
	users := doorUsers{dir: t.TempDir(), read: func() (*remote.Door, error) { return &remote.Door{}, nil }, log: report.New(io.Discard, false, 0)}
	for _, c := range []struct {
		args               []string
		wait, refused, odd int
	}{
		{[]string{"uids", "/tree/prod"}, doorWaitRanOut, doorAskRefused, doorCouldNotTell},
		{[]string{"judge", "", "file", "", "/tree/prod"}, doorWaitRanOut, doorAskRefused, doorCouldNotTell},
		{[]string{"free", "/tree/prod"}, doorAskRefused, doorAskRefused, doorAskRefused},
		{[]string{"compose", "", "file", "", "/tree/prod", "up"}, 1, 1, 1},
	} {
		side := &doorSide{policy: door.Policy{Project: "shop"}, log: report.New(io.Discard, false, 0), handedOver: handedOver(c.args)}
		if code := side.begin(users, c.args); code != 0 {
			t.Fatalf("%s: begin exit %d", c.args[0], code)
		}
		wait, refused, odd := fmt.Errorf("refused: %w", waitEnded("another edit")), report.Refused(errors.New("refused: no")), errors.New("refused: unread")
		if got := []int{side.exitOf(wait), side.exitOf(refused), side.exitOf(odd)}; !slices.Equal(got, []int{c.wait, c.refused, c.odd}) {
			t.Errorf("%s: exits %v for a wait, a refusal and the rest, want %v", c.args[0], got, []int{c.wait, c.refused, c.odd})
		}
	}
}

// openFilesHelper runs doorLimits and doorFewFiles for TestDoorRaisesItsOpenFiles and
// TestDoorRunsWithNoCPULimit, under the limits that test set, refusing as the door does into
// the refusals' log the test names (DEVOPSY_TEST_OPEN_FILES), else failing where the open
// files' soft limit stayed under the floor or a limit the door runs without stayed.
func openFilesHelper() {
	err := doorLimits()
	if err == nil {
		doorLog = os.Getenv("DEVOPSY_TEST_OPEN_FILES")
		err = doorFewFiles()
	}
	if err != nil {
		os.Exit(doorRefused(doorCouldNotTell, err))
	}
	var l unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &l); err != nil || l.Cur < doorOpenFiles {
		fmt.Printf("the open files' limit: %+v (%v)\n", l, err)
		os.Exit(1)
	}
	for _, u := range doorUnlimited {
		if err := unix.Getrlimit(u.resource, &l); err != nil || l.Cur != unix.RLIM_INFINITY {
			fmt.Printf("the %s limit: %+v (%v)\n", u.what, l, err)
			os.Exit(1)
		}
	}
	os.Exit(0)
}

// A refusal is recorded (its line in the refusals' log, its door-refused line) before it is
// said, whatever its caller does with the door's stderr: a caller that closed its reading end
// ends the door at its first word, one that leaves it full and unread holds the door there,
// and the admin still reads the refusal. A start refused to fix is the example: its one line
// written is its refusal's.
func TestADoorRefusalIsRecordedWhateverItsStderr(t *testing.T) {
	t.Parallel()
	for name, fill := range map[string]bool{"its reading end closed": false, "full and unread": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			doorImageFake(t, dir)
			log, kept := filepath.Join(dir, "activity.log"), filepath.Join(dir, "refused.log")
			write(t, log, "", 0o600)
			// The door's stderr, a pipe its caller never reads: closed at its reading end, or full.
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			defer w.Close()
			if fill {
				// One look at the descriptor: each Fd sets it to block again.
				fd := int(w.Fd())
				if err := syscall.SetNonblock(fd, true); err != nil {
					t.Fatal(err)
				}
				for buf := make([]byte, 4096); ; {
					if _, err := syscall.Write(fd, buf); err != nil {
						break
					}
				}
				if err := syscall.SetNonblock(fd, false); err != nil {
					t.Fatal(err)
				}
			} else {
				r.Close()
			}
			c := exec.Command(os.Args[0], "-test.run", "^$")
			c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_LOG="+kept, "DEVOPSY_TEST_DOOR_ASKED=up",
				"DEVOPSY_TEST_DOOR_VERB=up --pull always", "DEVOPSY_TEST_DOOR_ACTIVITY="+log, "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			c.Stderr = w
			if err := c.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() {
				_ = c.Wait()
				close(done)
			}()
			// Recorded, or the door ended: whichever comes first.
			recorded := func() bool {
				return readString(kept) != "" && strings.Contains(readString(log), `"kind":"`+activity.KindDoorRefused+`"`)
			}
			ended := false
			for until := time.Now().Add(startWait); !recorded() && !ended && time.Now().Before(until); {
				select {
				case <-done:
					ended = true
				case <-time.After(10 * time.Millisecond):
				}
			}
			if !ended {
				_ = c.Process.Kill()
				<-done
			}
			if !recorded() {
				t.Errorf("a start refused left no record (the door: %s): the refusals' log %q, the activity log:\n%s", c.ProcessState, readString(kept), readString(log))
			}
		})
	}
}

// Every request word of the door's but down, a compose verb, has its words on a door-refused
// line (activity.DoorAskedWords): the line says what was asked, never a word only the door uses.
func TestEveryDoorRequestHasRefusalWords(t *testing.T) {
	t.Parallel()
	for _, r := range doorRequests {
		if _, ok := activity.DoorAskedWords[r]; !ok && r != "down" {
			t.Errorf("the door's request %q has no words for its refusal's line", r)
		}
	}
}
