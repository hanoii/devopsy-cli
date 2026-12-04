package remote

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// proofSink is a report.Sink keeping plain bytes and proven lines apart.
type proofSink struct {
	mu     sync.Mutex
	plain  strings.Builder
	proven []string
}

func (p *proofSink) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.plain.Write(b)
}

func (p *proofSink) Proven(line string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.proven = append(p.proven, line)
}

func (p *proofSink) Relayed(line string) { p.Proven("relayed " + line) }

// A session's head makes its token on the server and hands it to each devopsy the script calls,
// by name (the head's function) or by devopsyCall, and to nothing else: no tool the script runs,
// no shell it starts, and no variable left set after a call, the head's own variable (ProofVar)
// included in a session that starts with that name exported (sshd's SetEnv, a login file's
// export). What a call frames with it is proven at the operator; a -t session's calls get no
// token, and nothing is proven.
//
// Not parallel: it sets DEVOPSY_SSH_COMMAND and PATH (t.Setenv).
func TestProofHead(t *testing.T) {
	bin := t.TempDir()
	write(t, filepath.Join(bin, "fakessh"), "#!/bin/sh\nfor a; do s=$a; done\nexec sh -c \"$s\"\n")
	// The server's devopsy: what it got on stdout, a line framed with it on stderr.
	write(t, filepath.Join(bin, "devopsy"), `#!/bin/sh
echo "$1 got ${#`+ProofEnv+`} project=${COMPOSE_PROJECT_NAME:-unset}"
printf '\036%s:%s\037%s\n' "$`+ProofEnv+`" "devopsy: said by $1" "$`+ProofEnv+`" >&2
`)
	for _, f := range []string{"fakessh", "devopsy"} {
		if err := os.Chmod(filepath.Join(bin, f), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("DEVOPSY_SSH_COMMAND", filepath.Join(bin, "fakessh"))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	script := "devopsy one\n" + devopsyCall("shop", []string{"two"}, false) + "\n" +
		`env | grep -c ` + ProofEnv + ` || true
sh -c 'echo "inner ${` + ProofEnv + `:-none}"'
echo "after ${COMPOSE_PROJECT_NAME:-unset} ${` + ProofEnv + `:-unset}"
` + devopsyCall("", []string{"three"}, true) + "\n"
	for _, tty := range []bool{false, true} {
		var out strings.Builder
		errs := &proofSink{}
		if _, err := (Call{Target: &Target{Host: "h"}, Script: script, Stdin: strings.NewReader(""), Stdout: &out, Stderr: errs, TTY: tty}).Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		n := "32"
		if tty {
			n = "0"
		}
		want := "one got " + n + " project=unset\ntwo got " + n + " project=shop\n0\ninner none\nafter unset unset\nthree got " + n + " project=unset\n"
		if out.String() != want {
			t.Errorf("tty %v: the calls got\n%s\nwant\n%s", tty, out.String(), want)
		}
		proven := strings.Join(errs.proven, "\n")
		if !tty && proven != "devopsy: said by one\ndevopsy: said by two\ndevopsy: said by three" {
			t.Errorf("proven: %q, plain %q", proven, errs.plain.String())
		}
		if tty && (proven != "" || strings.Contains(errs.plain.String(), "devopsy-internal-proof")) {
			t.Errorf("a -t session: proven %q, plain %q", proven, errs.plain.String())
		}
	}
	for _, start := range [][]string{nil, {ProofVar + "=x"}} {
		cmd := exec.Command("sh", "-c", proofHead(false)+"env\nsh -c 'echo \"inner ${"+ProofVar+":-none}\"'\n")
		cmd.Env = append([]string{"PATH=/usr/bin:/bin"}, start...)
		var out, errs strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &errs
		if err := cmd.Run(); err != nil {
			t.Fatalf("%v:\n%s", err, errs.String())
		}
		token := strings.TrimSpace(strings.TrimPrefix(errs.String(), report.ProofAnnounce))
		if !report.ValidToken(token) {
			t.Fatalf("no token announced: %q", errs.String())
		}
		if strings.Contains(out.String(), token) {
			t.Errorf("a session started with %q: what the script runs got the session's token in its environment, as %s", start, ProofVar)
		}
	}
}

// A line a script says through framedLines too long for one frame (a sync's marker with a
// server's host keys, a message naming long paths) still reaches the operator proven, as a line
// the server's devopsy says goes in parts (report.Frames): a marker in it still steers.
func TestFramedLines(t *testing.T) {
	t.Parallel()
	keys := strings.Repeat("ssh-rsa AAAAB3NzaC1yc2E,", 200)
	cmd := exec.Command("sh", "-c", proofHead(false)+"base=/srv/shop/prod sync_id=1.2 sync_hostkeys="+Quote(keys)+"\n"+
		framedLines(SyncMarker+`$base	$sync_id	${sync_hostkeys:-}`)+"\n")
	var errs strings.Builder
	cmd.Stderr = &errs
	if err := cmd.Run(); err != nil {
		t.Fatalf("%v: %q", err, errs.String())
	}
	got := &proofSink{}
	r := report.NewProofReader(got)
	_, _ = r.Write([]byte(errs.String()))
	r.Flush()
	if want := SyncMarker + "/srv/shop/prod\t1.2\t" + keys; len(got.proven) != 1 || got.proven[0] != want {
		t.Errorf("a long marker not proven: proven %d lines, plain %d bytes", len(got.proven), got.plain.Len())
	}
	// The frames a script writes are the bytes report.Frames makes of the same lines: the same
	// escapes (controls, bidi controls, bytes that are no UTF-8, a tab kept), the same kinds, the
	// parts cut at the same bytes, a character's start (two and four bytes wide), after the
	// escapes, short lines together and a long one among them; lines the script knows before it
	// runs (literal, no expansion) and lines it expands alike.
	long := "a" + strings.Repeat("é", 4500) + strings.Repeat("😀", 1000)
	for _, c := range []struct {
		lines   []string
		literal bool
	}{
		{[]string{"devopsy: one", "devopsy: | $ devopsy @prod --log"}, true},
		{[]string{"devopsy: one", "devopsy: | two"}, false},
		{[]string{"devopsy: café"}, true},
		{[]string{"devopsy: short", strings.Repeat("ab ", 2000)}, true},
		{[]string{"a" + strings.Repeat("é", 2500)}, false},
		{[]string{long}, false},
		{[]string{"devopsy: short", long, "devopsy: after"}, false},
		{[]string{"devopsy: a\x1b[31mred\x1b[0m\x07bell\rcr\x7fdel\ttab", "devopsy: rs\x1e0123us\x1f end"}, false},
		{[]string{"devopsy: c1 \u0085 nbsp \u00a0 bidi \u202e x \u2066 y \u2069 fffd \ufffd \u200b"}, false},
		{[]string{"devopsy: \xff \xc3 alone \xc0\x80 \xe0\x80\x80 \xed\xa0\x80 \xf4\x90\x80\x80 \xf5\x80 \xe2\x82 \xf0\x9f\x98 end\xc3"}, false},
		{[]string{strings.Repeat("\x1b", 1000) + strings.Repeat("é", 500), "x" + strings.Repeat("\x01é", 1500)}, false},
	} {
		lines := c.lines
		script := proofHead(false)
		var refs []string
		for i, l := range lines {
			if c.literal {
				refs = append(refs, l)
				continue
			}
			script += fmt.Sprintf("l%d='%s'\n", i, l)
			refs = append(refs, fmt.Sprintf("$l%d", i))
		}
		cmd := exec.Command("sh", "-c", script+framedLines(refs...)+"\n")
		var errs strings.Builder
		cmd.Stderr = &errs
		if err := cmd.Run(); err != nil {
			t.Fatalf("%v: %q", err, errs.String())
		}
		head, framed, _ := strings.Cut(errs.String(), "\n")
		token := strings.TrimPrefix(head, report.ProofAnnounce)
		var want strings.Builder
		for _, w := range report.Frames(token, strings.Join(lines, "\n"), false) {
			want.Write(w)
		}
		if framed != want.String() {
			t.Errorf("lines %.60q (literal %v) framed by the script:\n%.300q\nnot as report.Frames frames them:\n%.300q", strings.Join(lines, "|"), c.literal, framed, want.String())
		}
	}
}

// A holder whose session is gone turns its output to .devopsy-sync.log, a file other users read:
// its devopsy calls from then on get no token (the real --say, sayCase), and the file holds none.
func TestHolderGoneDropsItsToken(t *testing.T) {
	t.Parallel()
	bin, base := t.TempDir(), t.TempDir()
	write(t, filepath.Join(bin, "devopsy"), "#!/bin/sh\nexit 0\n")
	if err := os.Chmod(filepath.Join(bin, "devopsy"), 0o755); err != nil {
		t.Fatal(err)
	}
	script := proofHead(false) + "base=" + Quote(base) + "\nsync_id=1.2\nexec 3</dev/null\n" + syncWait() + "devopsy --say info after\n"
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
	var errs strings.Builder
	cmd.Stderr = &errs
	if err := cmd.Run(); err != nil {
		t.Fatalf("%v:\n%s\n%s", err, errs.String(), readFile(filepath.Join(base, ".devopsy-sync.log")))
	}
	token := strings.TrimSpace(strings.TrimPrefix(strings.SplitN(errs.String(), "\n", 2)[0], "devopsy-internal-proof "))
	if len(token) != 32 || !strings.Contains(errs.String(), token+":"+SyncMarker) {
		t.Fatalf("no token made, or the marker not framed with it:\n%q", errs.String())
	}
	log := readFile(filepath.Join(base, ".devopsy-sync.log"))
	if !strings.HasSuffix(log, ": no answer from devopsy\ndevopsy: after\n") || strings.Contains(log, token) || strings.ContainsAny(log, "\x1e\x1f") {
		t.Errorf("the sync log holds %q", log)
	}
}

// A server that makes no token (od failing here) says so and runs nothing of the script.
func TestProofHeadWithoutAToken(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	write(t, filepath.Join(bin, "od"), "#!/bin/sh\nexit 1\n")
	if err := os.Chmod(filepath.Join(bin, "od"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", proofHead(false)+"echo ran\n")
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
	var out, errs strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errs
	err := cmd.Run()
	if cmd.ProcessState.ExitCode() != 1 || out.String() != "" || errs.String() != "devopsy: error: this server made no token for the session from /dev/urandom: nothing ran\n" {
		t.Errorf("%v: stdout %q, stderr %q", err, out.String(), errs.String())
	}
}

// The leak check records a write past a session's reader that holds a frame's start or end or
// a token announced, and a line that starts as devopsy's, whatever the writes it came in, and
// passes every write on as it came; a script's text that says how to announce one (a fake ssh
// echoing it) is no leak, and neither is a line that only holds devopsy's words.
func TestLeakCheckRecords(t *testing.T) {
	t.Parallel()
	record := filepath.Join(t.TempDir(), "leaks")
	var out strings.Builder
	w := &leakWriter{w: &out, record: record}
	writes := []string{"plain\n", "printf 'devopsy-internal-proof %s\\n' \"$dv_proof\"\n", "a\x1eb\n", "devopsy-internal-proof 0123456789abcdef0123456789abcdef\n", "c\x1f\n",
		"a step said devopsy: x\n", "devo", "psy: error: unproven\n"}
	for _, p := range writes {
		if _, err := w.Write([]byte(p)); err != nil {
			t.Fatal(err)
		}
	}
	got := readFile(record)
	if out.String() != strings.Join(writes, "") || strings.Count(got, "\n") != 4 || strings.Contains(got, "plain") || strings.Contains(got, "printf") ||
		strings.Contains(got, "a step said") || !strings.Contains(got, `"devopsy: error: unproven"`) {
		t.Errorf("passed %q, recorded %q", out.String(), got)
	}
}

// A script that takes its token from its environment (ProofTaken) or its stdin (ProofRead) keeps
// it only as 32 lowercase hex digits, the head's one check (tokenKept), else holds none, and
// leaves the variable to nothing it runs.
func TestTakenTokenKeptOnlyWhole(t *testing.T) {
	t.Parallel()
	const good = "0123456789abcdef0123456789abcdef"
	for value, kept := range map[string]bool{
		good:                        true,
		strings.ToUpper(good):       false,
		good[:31]:                   false,
		good + "0":                  false,
		good[:31] + "g":             false,
		good[:16] + " " + good[17:]: false,
		"":                          false,
	} {
		want := ""
		if kept {
			want = value
		}
		show := `printf '%s|%s' "$` + ProofVar + `" "${` + ProofEnv + `+set}"`
		taken := exec.Command("sh", "-c", ProofTaken()+show)
		taken.Env = []string{"PATH=/usr/bin:/bin", ProofEnv + "=" + value}
		read := exec.Command("sh", "-c", ProofRead()+show)
		read.Env, read.Stdin = []string{"PATH=/usr/bin:/bin"}, strings.NewReader(value+"\n")
		for name, cmd := range map[string]*exec.Cmd{"taken": taken, "read": read} {
			out, err := cmd.Output()
			if err != nil || string(out) != want+"|" {
				t.Errorf("%s %q: %q (%v), want %q", name, value, out, err, want+"|")
			}
		}
	}
}
