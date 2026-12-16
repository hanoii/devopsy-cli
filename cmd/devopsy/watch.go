package main

import (
	"bytes"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// runWatchSession is the hidden --watch-session <pid> [--answer-fd <fd>]
// [--armed <file>] [--heartbeat <seconds>], which a script on a server starts in the
// background with the session's stdin (remote.WatchSessionFlag). It
// passes what comes in on to the fd, the only write end of a fifo whose
// read end is the script's fd 3 (a sync's go or abort), and, when stdin
// ends, the session gone, closes it: no answer. With --armed, it then
// takes the file (renamed to <file>.fired) and sends SIGTERM to the
// script, pid, and everything it runs: its process group when the script
// or its login shell leads one, as under sshd, else the script alone,
// which cancels a release before its switch (fetch_sig). The script disarms it by taking
// the file first, right before its switch: one rename or the other
// succeeds, never both, so a SIGTERM never lands past a switch the
// script went on with. A script that waits for a byte first (waitBeat:
// a sync's holder past its lock wait, an activation before its switch, a
// reload, a --no-code restore, a take past its stopped pass) renames it to <file>.next instead: disarm
// at the next zero byte (a beat, or
// devopsy's answer to remote.BeatMarker; never once an answer came, an
// abort), which a live session sends within a beat, so a session that
// went silent while the script waited is still taken for gone before anything changes (the next byte
// renames it to <file>.off, the silence takes it as the armed file). With --record, the
// operation's activity record, it writes the operation's end, cancelled, once it took the
// armed file and before its SIGTERM: the script finds the record taken and writes none. A
// file, not a signal: one sent before this process could handle it would
// kill it, and with it a sync's answer.
// Nothing is sent once the script is gone (this process is no longer its
// child). With --heartbeat, devopsy sends a zero byte every few seconds
// (remote.HeartbeatEnv), never passed on: that many seconds without a
// byte is the session gone too, a connection that died silently.
func runWatchSession(args []string) int {
	const watchUsage = remote.WatchSessionFlag + " <pid> [--answer-fd <fd>] [--armed <file>] [--record <file>] [--heartbeat <seconds>]"
	if len(args) < 1 {
		return usage(nil, cli.UsageError{Flag: remote.WatchSessionFlag, Needs: "<pid>", Usage: watchUsage})
	}
	pid, err := strconv.Atoi(args[0])
	if err != nil || pid <= 1 {
		return usage(nil, cli.UsageError{Flag: remote.WatchSessionFlag, Word: args[0], Details: []string{"not a pid"}, Usage: watchUsage})
	}
	var answer = -1
	var armed, record string
	var quiet time.Duration
	for i := 1; i < len(args); i++ {
		switch {
		case args[i] == "--armed" && i+1 < len(args):
			armed = args[i+1]
			i++
		case args[i] == "--record" && i+1 < len(args):
			record = args[i+1]
			i++
		case args[i] == "--heartbeat" && i+1 < len(args):
			secs, err := strconv.Atoi(args[i+1])
			if err != nil || secs < 1 {
				return usage(nil, cli.UsageError{Flag: remote.WatchSessionFlag + " --heartbeat", Word: args[i+1], Details: []string{"not seconds"}, Usage: watchUsage})
			}
			quiet = time.Duration(secs) * time.Second
			i++
		case args[i] == "--answer-fd" && i+1 < len(args):
			if answer, err = strconv.Atoi(args[i+1]); err != nil || answer < 3 {
				return usage(nil, cli.UsageError{Flag: remote.WatchSessionFlag + " --answer-fd", Word: args[i+1], Details: []string{"not an fd"}, Usage: watchUsage})
			}
			i++
		default:
			return usage(nil, cli.UsageError{Flag: remote.WatchSessionFlag, Word: args[i], Usage: watchUsage})
		}
	}
	// The terminal's signals are the script's, and a write to a gone
	// session never matters here.
	signal.Ignore(syscall.SIGINT, syscall.SIGHUP, syscall.SIGPIPE)

	var out *os.File
	if answer >= 0 {
		out = os.NewFile(uintptr(answer), "answer")
	}
	// Only a zero byte before any answer disarms at the next byte: a beat,
	// or devopsy's answer to remote.BeatMarker. An answer that early is an
	// abort (devopsy interrupted before a sync's marker), the session's
	// end right behind it, and a beat written after it says nothing more.
	answered := false
	_, _ = readQuiet(os.Stdin, quiet, func(b []byte) error {
		live := b
		if i := bytes.IndexFunc(b, func(r rune) bool { return r != 0 }); i >= 0 {
			live = b[:i]
		}
		if armed != "" && !answered && len(live) > 0 {
			_ = os.Rename(armed+".next", armed+".off")
		}
		answered = answered || len(live) < len(b)
		if b = bytes.ReplaceAll(b, []byte{0}, nil); len(b) > 0 && out != nil {
			_, _ = out.Write(b)
		}
		return nil
	})
	if out != nil {
		out.Close()
	}
	if armed == "" {
		return 0
	}
	if os.Getppid() != pid {
		os.Remove(armed)
		os.Remove(armed + ".next")
		return 0
	}
	if os.Rename(armed, armed+".fired") != nil && os.Rename(armed+".next", armed+".fired") != nil {
		// The script took it: disarmed.
		return 0
	}
	// Taken: the script cannot disarm any more, and finds it to know
	// nobody reads the session (it removes it; prelude a stale one). The
	// operation is cancelled from here whatever the script does next: its
	// end, written now, before the kill that ends this process too (a job
	// in the script's group), and before any return below.
	if record != "" {
		activityLog().End(record, time.Now(), func(l *activity.Line) { l.Result = activity.ResultCancelled })
	}
	// The script's group: it leads one under sshd when the login shell
	// execs it (bash -c), else its parent, the login shell, does, the
	// session's own (dash -c, which never execs the last command). A
	// group of anything else (a test's) is not the script's: it alone.
	pgid, err := syscall.Getpgid(pid)
	if err != nil {
		return 0
	}
	if sid, err := unix.Getsid(pid); pgid == pid || (err == nil && sid == pgid && parentPid(pid) == pgid) {
		_ = syscall.Kill(-pgid, syscall.SIGTERM)
	} else {
		_ = syscall.Kill(pid, syscall.SIGTERM)
	}
	return 0
}

// parentPid is pid's parent, from /proc (Linux, where servers run), or 0.
func parentPid(pid int) int {
	st, _ := procStat(strconv.Itoa(pid))
	return st.ppid
}
