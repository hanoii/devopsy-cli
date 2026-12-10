package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"golang.org/x/term"
)

// The operator's side of --export, --import and --import --resolved: their sessions and what
// they ask.

// importArgs parses --import's arguments: <service> [--accept-image
// <service>] [--yes] [--resolved], u what is wrong with them.
func importArgs(args []string) (name string, yes, resolved bool, accept []string, u *cli.UsageError) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--yes" || a == "-y":
			yes = true
		case a == "--resolved":
			resolved = true
		case a == "--accept-image" && valueMissing(args, i):
			return "", false, false, nil, &cli.UsageError{Flag: cli.ImportFlag + " --accept-image", Needs: serviceList}
		case a == "--accept-image":
			i++
			accept = acceptImage(accept, args[i])
		case name == "" && !strings.HasPrefix(a, "-"):
			name = a
		default:
			return "", false, false, nil, &cli.UsageError{Flag: cli.ImportFlag, Word: a}
		}
	}
	switch {
	case name == "":
		return "", false, false, nil, &cli.UsageError{Flag: cli.ImportFlag, Needs: "<service>"}
	case resolved && len(accept) > 0:
		return "", false, false, nil, &cli.UsageError{Flag: cli.ImportFlag + " --resolved", Word: "--accept-image"}
	}
	return name, yes, resolved, accept, nil
}

// runRemoteExport implements devopsy @<target> --export <service>: one
// session running devopsy --export in the current release, its stdout
// through as it is (never colored).
func runRemoteExport(t *remote.Target, projectName string, args []string) int {
	if len(args) != 1 || strings.HasPrefix(args[0], "-") {
		return usage(t, cli.WordsError(cli.ExportFlag, args, "<service>"))
	}
	if term.IsTerminal(int(os.Stdout.Fd())) {
		return fail(cli.ExportFlag + " writes " + args[0] + "'s data to stdout: redirect it (> " + args[0] + ".data) or pipe it (| devopsy " + cli.ImportFlag + " " + args[0] + ")")
	}
	// stdin is a pipe kept open with a heartbeat: the server stops the
	// export when the session goes, even silently.
	r, w, err := os.Pipe()
	if err != nil {
		return failErr(err)
	}
	defer r.Close()
	defer w.Close()
	defer heartbeat(w)()
	code, err := remote.Call{Target: t, Script: "export " + remote.SyncWatchEnv + "=1\n" + remote.ExportScript(t, projectName, args[0]), Heartbeat: true, Stdin: r, Stdout: os.Stdout}.Run(context.Background())
	if err != nil {
		return failErr(err)
	}
	if code == sshLost {
		report.Say(report.ErrorLevel, lostSays(t, "", "the export is incomplete, and "+staysDown), nil, remote.SeeHint(targetRef(t), "its state", "--status"))
	}
	return code
}

// runRemoteImport implements devopsy @<target> --import <service> [--yes]:
// asks for the environment's name on the terminal (stdin is the data),
// then one session running devopsy --import in the current release, with
// stdin through and the end line after it. The server's first write waits
// for a byte (remote.ImportMarker), which devopsy sends unless
// interrupted: a Ctrl-C before it imports nothing, and after it the
// import goes on on the server, said; a second ends the session.
func runRemoteImport(t *remote.Target, projectName string, args []string) int {
	name, yes, resolved, accept, u := importArgs(args)
	if u != nil {
		return usage(t, *u)
	}
	if resolved {
		return runRemoteResolved(t, projectName, name, yes)
	}
	if term.IsTerminal(int(os.Stdin.Fd())) {
		return failErr(stdinFailure(name))
	}
	if !yes {
		if err := confirmImport(t, name); err != nil {
			return failErr(err)
		}
	}
	// stdin through, then the end line only once it ended cleanly: the
	// server tells a complete stream from a cut session by it.
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return failErr(err)
	}
	end := "\n-- devopsy import end " + hex.EncodeToString(nonce) + " --\n"
	// The session opens with the data's first byte: the server takes a
	// pause of remote.DataQuietBeats for a session gone, and a writer
	// may be slow to start (an export waiting for its environment's
	// sync lock, or dumping first). After that, data flows.
	in := bufio.NewReader(os.Stdin)
	_, _ = in.Peek(1)
	r, w, err := os.Pipe()
	if err != nil {
		return failErr(err)
	}
	// stdin stays open after the end line, for the byte; closed, the
	// server imports nothing.
	var mu sync.Mutex
	closed, started := false, false
	closeIn := func() {
		if !closed {
			closed = true
			w.Close()
		}
	}
	go func() {
		_, err := io.Copy(w, in)
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			closeIn()
		} else if !closed {
			_, _ = io.WriteString(w, end)
		}
	}()
	shown := remote.Show(t)
	errW := shown.Err
	// The first marker only: one byte starts the data.
	marks := map[string]func(string){remote.ImportMarker: func(string) {
		mu.Lock()
		defer mu.Unlock()
		if !closed && !started {
			_, _ = w.Write([]byte{0})
			started = true
		}
	}}
	ctx, kill := context.WithCancel(context.Background())
	defer kill()
	sigs, taken, stopSigs := interrupts(nil)
	defer stopSigs()
	type result struct {
		code int
		err  error
	}
	done := make(chan result, 1)
	go func() {
		// Gated: the data goes once the script holds the release lock,
		// so a session cut while it waits leaves an empty stdin there,
		// and nothing stops.
		code, err := remote.Call{Target: t, Script: remote.ImportScript(t, projectName, name, end, strings.Join(accept, " ")), Stdin: r, Stderr: errW, Marks: marks, Gate: true,
			Steered: true, Interrupted: taken}.Run(ctx)
		done <- result{code, err}
	}()
	var res result
	interrupted := false
wait:
	for {
		select {
		case res = <-done:
			break wait
		case <-sigs:
			mu.Lock()
			first := !interrupted
			interrupted = true
			if first && started {
				goesOnSays(t, "import of "+name, "", remote.SeeHint(targetRef(t), "how it ends", "--status")).say(report.Default(), report.WarnLevel)
			} else if first {
				report.Error("interrupted: nothing imported into @" + targetRef(t) + ", and what was stopped there comes back")
				closeIn()
				// What the pipe holds already never goes either: a script
				// still waiting for the lock then reads an empty stdin.
				r.Close()
			} else {
				kill()
			}
			mu.Unlock()
		}
	}
	shown.Flush()
	r.Close()
	mu.Lock()
	closeIn()
	wasStarted := started
	mu.Unlock()
	if res.err != nil {
		return failErr(res.err)
	}
	switch {
	case wasStarted && ctx.Err() != nil:
		report.Say(report.WarnLevel, "the session is ended: the import of "+name+" on @"+targetRef(t)+" goes on by itself", nil, remote.SeeHint(targetRef(t), "how it ends", "--status"))
		return 130
	case wasStarted && res.code == sshLost:
		report.Say(report.ErrorLevel, lostSays(t, "during the import", "the import was under way there"), nil, remote.SeeHint(targetRef(t), "how it ends", "--status"))
		return sshLost
	case interrupted && !wasStarted:
		return 130
	case res.code == sshLost:
		// Before the byte the server waits for (ImportMarker), it never
		// writes: no byte within its quiet time, it restores what it
		// stopped (killed, the next lock-taker does).
		report.Say(report.ErrorLevel, lostSays(t, "before the import started", "nothing imported there, and "+staysDown), nil, remote.SeeHint(targetRef(t), "its state", "--status"))
		return sshLost
	}
	return res.code
}

// runRemoteResolved implements devopsy @<target> --import <service>
// --resolved: a read-only session finds the mark and what the import
// kept down (refusing there: no mark, another service's, a sync's, a
// restore's, or the import still running), asks for the environment's full name, then
// a session under the release lock checks again and starts them.
func runRemoteResolved(t *remote.Target, projectName, name string, yes bool) int {
	var out bytes.Buffer
	code, err := remote.Call{Target: t, Script: remote.ResolvedCheckScript(t), Stdin: bytes.NewReader(nil), Stdout: &out}.Run(context.Background())
	if err != nil {
		return failErr(err)
	}
	if code != 0 {
		return code
	}
	var mark *remote.Incomplete
	var down []string
	importing, settle := false, false
	for _, line := range strings.Split(out.String(), "\n") {
		key, value, _ := strings.Cut(strings.TrimRight(line, "\r"), "\t")
		if k, v, ok := strings.Cut(key, " "); ok && k == "stop" {
			down = append(down, v)
			continue
		}
		switch key {
		case "importing":
			importing = true
		case "settle":
			settle = true
		case "mark":
			mark = remote.ParseMark(value)
		}
	}
	switch {
	case importing:
		return failErr(&report.Failure{Msg: "an import into @" + targetRef(t) + " still runs: nothing resolved", Remedies: []report.Remedy{remote.SeeHint(targetRef(t), "it", "--status")}})
	case mark == nil:
		return fail("no import of " + name + " to resolve on @" + targetRef(t) + ": its data has no mark")
	case mark.IsRestore():
		fixes := remote.RestoreFixes(remote.HintAddress(t), mark.From, t.Parent != "")
		return failErr(&report.Failure{Msg: "the restore of snapshot " + mark.From + " into @" + targetRef(t) + " did not complete: --resolved is for imports: nothing resolved", Remedies: fixes})
	case !mark.IsImport() || settle:
		return failErr(&report.Failure{Msg: "@" + targetRef(t) + "'s data is from a sync that did not complete, and only a sync completes it: nothing resolved", Remedies: []report.Remedy{report.Fix("sync it:", "devopsy @"+remote.HintAddress(t)+" --sync"), remote.ResetFix(remote.HintAddress(t))}})
	case mark.From != name:
		return failErr(&report.Failure{Msg: "the import that did not complete on @" + targetRef(t) + " is " + mark.From + "'s, not " + name + "'s: nothing resolved", Remedies: []report.Remedy{report.Fix("resolve that one:", "devopsy @"+targetRef(t)+" "+cli.ImportFlag+" "+mark.From+" --resolved")}})
	}
	if !yes {
		// What the record holds is what starts: the imported service only
		// when it ran before the import.
		left := "nothing was left stopped"
		others := slices.DeleteFunc(slices.Clone(down), func(s string) bool { return s == name })
		switch {
		case slices.Contains(down, name) && len(others) > 0:
			left = name + " was left stopped with " + report.JoinAnd(others)
		case slices.Contains(down, name):
			left = name + " was left stopped"
		case len(others) == 1:
			left = others[0] + " was left stopped"
		case len(others) > 1:
			left = report.JoinAnd(others) + " were left stopped"
		}
		what := fmt.Sprintf("the import of %s into %s did not complete; %s: this starts them on the data the import left", name, t.Path, left)
		if err := typeToGoOn(what, nil, envWord(t), "nothing resolved", false, yesFix(commandWith(nil), false)); err != nil {
			return failErr(err)
		}
	}
	code, err = remote.Call{Target: t, Script: remote.ResolvedScript(t, projectName, name), Stdin: bytes.NewReader(nil)}.Run(context.Background())
	if err != nil {
		return failErr(err)
	}
	if code == sshLost {
		report.Say(report.ErrorLevel, lostSays(t, "", "the import of "+name+" may not be resolved there"), nil,
			report.Hint("this shows whether its mark is still there:", "devopsy @"+targetRef(t)+" --status"), report.Fix("", "devopsy @"+targetRef(t)+" --import "+name+" --resolved"))
	}
	return code
}

// confirmImport asks for the environment's name before its data is
// replaced, like --sync, on the terminal itself: stdin carries the data.
// Without a terminal it fails: --yes is the way there.
func confirmImport(t *remote.Target, name string) error {
	where := t.Host + ":" + t.Path
	return typeToGoOn(fmt.Sprintf("this replaces %s's data on @%s (%s) with what stdin carries", name, targetRef(t), where), nil,
		envWord(t), "nothing imported", true, yesFix(commandWith(nil), true))
}

// stdinFailure is an import of name run at a terminal: it reads the data from stdin, from an
// export or a file, in words: the unknown sits after a shell redirection or another command's
// pipe, where devopsy cannot refuse a placeholder copied unchanged.
func stdinFailure(name string) error {
	return &report.Failure{Msg: cli.ImportFlag + " reads " + name + "'s data from stdin", Remedies: []report.Remedy{
		report.Fix("pipe another environment's " + cli.ExportFlag + " " + name + " into it, or give it a file " + report.Example("< "+name+".tar")),
	}}
}

// dataOf names a service's data as a tar of it carries it: its entries of mnt, then its
// volumes, "none" without either.
func dataOf(s cli.SyncService) string {
	var parts []string
	for _, d := range s.Dirs {
		parts = append(parts, "mnt/"+d)
	}
	for _, v := range cli.VolumeKeys(s.Volumes) {
		parts = append(parts, "the volume "+v)
	}
	return cmp.Or(strings.Join(parts, ", "), "none")
}
