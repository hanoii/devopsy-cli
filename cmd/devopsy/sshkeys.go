package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/layout"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/vocab"
)

// errSaid is a failure already said, with its fix: nothing more to say.
var errSaid = errors.New("said")

// keyEditor is whose keys a --ssh-keys or a --ssh-keys-generate with a target edits on t's
// server: the deploy user's own, or with --for a project user's, over the usual session as
// the deploy user. command is the command as typed, flag and arguments, for the hint of a
// refusal asked as a project user.
type keyEditor struct {
	t             *remote.Target
	user, project string // the project user and its project (--for), "" for the deploy user's own
	command       string
}

// newKeyEditor is t's keys for flag and its args as typed.
func newKeyEditor(t *remote.Target, flag string, args []string) keyEditor {
	words := []string{flag}
	for _, a := range args {
		words = append(words, remote.QuoteWord(a))
	}
	return keyEditor{t: t, command: strings.Join(words, " ")}
}

// takeFor takes flag's --for, its project at args[*i+1], moving *i past it: a usage error for
// none, a second --for or a name devopsy refuses.
func (o *keyEditor) takeFor(flag string, args []string, i *int) *cli.UsageError {
	switch {
	case o.user != "":
		return &cli.UsageError{Flag: flag + " --for " + o.project, Word: "--for"}
	case *i+1 >= len(args):
		return &cli.UsageError{Flag: flag + " --for", Needs: "<project>"}
	case !remote.ValidName(args[*i+1]):
		return &cli.UsageError{Flag: flag + " --for", Word: args[*i+1], Details: []string{projectNameRule}}
	}
	*i++
	o.project, o.user = args[*i], door.UserOf(args[*i])
	return nil
}

// whose names whose keys these are in what devopsy says, and on, where: the server's, or its
// project user's on it.
func (o keyEditor) whose() (whose, on string) {
	if o.user != "" {
		return o.user, " on " + o.t.Host
	}
	return o.t.Host, ""
}

// run runs script, and turns a --for asked as a project user into the hint: the script knows
// the deploy user's name, and the host is the one typed.
func (o keyEditor) run(script string, in io.Reader, out *bytes.Buffer) (int, error) {
	code, err := remote.Call{Target: o.t, Script: script, Stdin: in, Stdout: out}.Run(context.Background())
	if err == nil && o.user != "" && code == remote.AskedAsProjectUser {
		refuseProjectUser(o.t, out.String(), "edit a project user's keys", o.command)
		return 0, errSaid
	}
	return code, err
}

// list reads the keys, each odd line and the server's clock, which judges an expiry-time
// (remote.ReadKeys); a code other than 0 is the script's exit, which said why (a refusal, a lock
// not taken) or ssh's, which says its own: the command's exit, nothing more to say, as add's and
// remove's.
func (o keyEditor) list() ([]remote.AuthorizedKey, []remote.OddLine, remote.Clock, int, error) {
	var buf bytes.Buffer
	code, err := o.run(remote.KeysReadScript(o.user, targetRef(o.t)), bytes.NewReader(nil), &buf)
	if err != nil || code != 0 {
		return nil, nil, remote.Clock{}, code, err
	}
	keys, odd, now, ok := remote.ReadKeys(buf.String())
	if !ok {
		return nil, nil, now, 0, errors.New("the server's listing of its keys is not in a form devopsy reads")
	}
	return keys, odd, now, 0, nil
}

// removeCommand is the command that removes word (a fingerprint or a line's id) from these keys.
func (o keyEditor) removeCommand(word string) string {
	words := "devopsy @" + targetRef(o.t) + " --ssh-keys"
	if o.user != "" {
		words += " --for " + o.project
	}
	return words + " remove " + word
}

// linesOf names lines ns of these keys, as whose and on (whose) say.
func (o keyEditor) linesOf(ns ...string) string {
	whose, on := o.whose()
	lines := "line " + strings.Join(ns, "")
	if len(ns) > 1 {
		lines = "lines " + strings.Join(ns[:len(ns)-1], ", ") + " and " + ns[len(ns)-1]
	}
	return lines + " of " + whose + "'s authorized keys" + on
}

// lineOf is linesOf for line n alone.
func (o keyEditor) lineOf(n int) string { return o.linesOf(strconv.Itoa(n)) }

// oddWarning is the warning about an odd line of these keys (remote.OddLine), with the hint that
// removes it by its id: a deploy user's line read as no key may still be one to an sshd that
// reads it otherwise, and a key in a form ssh-keygen does not write is one devopsy does not
// edit. A project user's odd line lets no one in (droppedLine).
func (o keyEditor) oddWarning(l remote.OddLine) {
	remove := report.Hint("to remove the line:", o.removeCommand(l.ID))
	if l.Key == nil {
		why := "an sshd that reads the line another way may let a key in by it"
		if o.user != "" {
			why = o.droppedLine()
		} else {
			remove = report.Hint("to remove the line, after checking it on the server:", o.removeCommand(l.ID))
		}
		report.Say(report.WarnLevel, o.lineOf(l.N)+" holds no key devopsy reads", []string{why}, remove)
		return
	}
	fp, _ := l.Key.Fingerprint()
	details, keep := []string{"sshd lets that key in", "devopsy does not list the key, count it as a way in or remove it by its fingerprint"}, "to keep the key, first add it from a public key file ssh-keygen wrote"
	if o.user != "" {
		details, keep = []string{o.droppedLine(), "devopsy does not list the key, nor remove it by its fingerprint"}, "to let the key in, add it from a public key file ssh-keygen wrote"
	}
	report.Say(report.WarnLevel, o.lineOf(l.N)+" holds "+fp+" in a form ssh-keygen does not write", details, report.Hint(keep), remove)
}

// droppedLine says why a project user's odd line lets no one in: sshd reads that user's keys
// from --authorized-keys, which prints only keys as ssh-keygen writes them.
func (o keyEditor) droppedLine() string {
	return "it lets no one in: sshd reads " + o.user + "'s keys through --authorized-keys, which leaves this line out"
}

// noWayWarning is the warning about a key of these keys sshd lets no one in by, why it does not
// (remote.AuthorizedKey.NoWayIn), listed all the same.
func (o keyEditor) noWayWarning(k remote.AuthorizedKey, why string) {
	fp, _ := k.Fingerprint()
	whose, on := o.whose()
	report.Say(report.WarnLevel, fp+" in "+whose+"'s authorized keys"+on+" lets no one in", []string{why}, report.Hint("to remove it:", o.removeCommand(fp)))
}

// unaddable is the refusal of key k from file, one devopsy adds no line of (nil for a key it
// adds): a key in a form ssh-keygen does not write, or one sshd lets no one in by (NoWayIn, by
// the line add writes, restricted or not; an expiry-time is the server's to judge,
// KeysAddScript), a certificate's fix the key it certifies, by the .pub beside a -cert.pub.
func (o keyEditor) unaddable(k remote.AuthorizedKey, file string, restricted bool) *report.Failure {
	fp, _ := k.Fingerprint()
	if !k.Standard() {
		return &report.Failure{Msg: file + " holds " + fp + " in a form ssh-keygen does not write",
			Remedies: []report.Remedy{report.Fix("add the key from a public key file ssh-keygen wrote, or ask the key's owner for one")}}
	}
	line := k
	if restricted {
		line.Options = remote.RestrictedOptions(k.Options)
	}
	why := line.NoWayIn(remote.Clock{})
	switch {
	case why == "":
		return nil
	case strings.Contains(k.Type, "cert"):
		f := &report.Failure{Msg: file + " is a certificate", Details: []string{"sshd lets no one in by a certificate in authorized keys"}}
		if pub, ok := strings.CutSuffix(file, "-cert.pub"); ok {
			f.Remedies = []report.Remedy{report.Fix("add the public key it certifies:", "devopsy @"+targetRef(o.t)+" "+keysAdd(o.project, pub+".pub", restricted))}
		} else {
			f.Remedies = []report.Remedy{report.Fix("add the public key it certifies")}
		}
		return f
	case !k.LetsIn():
		return &report.Failure{Msg: file + " holds an " + k.Type + " key", Details: []string{"OpenSSH 10's sshd no longer reads " + k.Type + " keys"},
			Remedies: []report.Remedy{report.Fix("add an ed25519, ecdsa or rsa key"), report.Hint("to make an ed25519 key, use --ssh-keys-generate")}}
	}
	return &report.Failure{Msg: fp + " from " + file + " would let no one in", Details: []string{why},
		Remedies: []report.Remedy{report.Fix("correct the options in " + file + ", then add the key again")}}
}

// add authorizes k, restricted (remote.RestrictedOptions, its file's options kept) or as it is,
// and says so: the command's exit.
func (o keyEditor) add(k remote.AuthorizedKey, restricted bool) int {
	if restricted {
		k.Options = remote.RestrictedOptions(k.Options)
	}
	fp, err := k.Fingerprint()
	if err != nil {
		return failErr(err)
	}
	// The line sent is the key as read, which reads back as that key: the server writes the line
	// the operator read, no byte a shell's read drops or a reader cuts at in it.
	if back, err := remote.ParseAuthorizedKey(k.Line()); err != nil || back == nil || *back != k {
		return fail("not a public key: " + report.OnOneLine(k.Line()))
	}
	var buf bytes.Buffer
	code, err := o.run(remote.KeysAddScript(o.user, targetRef(o.t)), strings.NewReader(remote.KeysAddInput(k)), &buf)
	if err == errSaid {
		return 1
	}
	if err != nil {
		return failErr(err)
	}
	if code != 0 {
		return code
	}
	what := "authorized " + fp
	if k.Comment != "" {
		what += " (" + k.Comment + ")"
	}
	if o.user != "" {
		what += " for " + o.user + " on " + o.t.Host + " in " + report.OnOneLine(buf.String())
	} else {
		what += " for " + o.t.Host + " in " + report.OnOneLine(buf.String())
	}
	if restricted {
		report.Info(what, "restricted: no pty and no forwarding, its file's own options kept, any command they allow still running as the user it logs in as")
	} else {
		report.Info(what)
	}
	return 0
}

// removeWord is what --ssh-keys remove takes.
const removeWord = "<fingerprint, comment or line id>"

// removeLine removes the odd line l (remote.KeysRemoveLineScript) and says so: the command's
// exit.
func (o keyEditor) removeLine(l remote.OddLine) int {
	var buf bytes.Buffer
	code, err := o.run(remote.KeysRemoveLineScript(o.user, targetRef(o.t)), strings.NewReader(l.ID+"\n"), &buf)
	if err == errSaid {
		return 1
	}
	if err != nil {
		return failErr(err)
	}
	if code != 0 {
		return code
	}
	// The lines the server dropped, which an edit since the listing may have moved, then the file.
	at, file, _ := strings.Cut(buf.String(), "\n")
	report.Info("removed " + o.linesOf(strings.Fields(at)...) + " (" + report.OnOneLine(file) + ")")
	return 0
}

// heldElsewhere is the refusal of the removal of fp while odd lines (holding) hold it in a form
// ssh-keygen does not write, key whether a key's own line holds it too: its fix removes those
// lines by their ids, then the key. A project user's is refused only for holding alone, its odd
// lines letting no one in (droppedLine).
func (o keyEditor) heldElsewhere(holding []remote.OddLine, fp string, key bool) *report.Failure {
	var at []string
	var cmds []string
	for _, l := range holding {
		at = append(at, strconv.Itoa(l.N))
		cmds = append(cmds, o.removeCommand(l.ID))
	}
	hold, text := " holds ", "remove the line"
	if len(holding) > 1 {
		hold, text = " hold ", "remove the lines"
	}
	if key {
		text += ", then the key"
		cmds = append(cmds, o.removeCommand(fp))
	}
	why := "sshd lets the key in by such a line, and devopsy removes one only by its id"
	if o.user != "" {
		why = "devopsy removes such a line only by its id"
	}
	return &report.Failure{Msg: o.linesOf(at...) + hold + fp + " in a form ssh-keygen does not write",
		Details: []string{why}, Remedies: []report.Remedy{report.Fix(text+":", cmds...)}}
}

// runSSHKeys implements devopsy @<target> --ssh-keys [--for <project>] [list | add <file>
// [--restricted] | remove <key>]: the keys of keyEditor. Public keys only ever travel;
// runSSHKeysGenerate makes a pair on the operator's machine.
func runSSHKeys(t *remote.Target, args []string) int {
	say := func(msg string, details ...string) { report.Info(msg, details...) }
	restricted := false
	ed := newKeyEditor(t, "--ssh-keys", args)
	var words []string
	for i := 0; i < len(args); i++ {
		switch a := args[i]; a {
		case "--restricted":
			restricted = true
		case "--for":
			if u := ed.takeFor("--ssh-keys", args, &i); u != nil {
				return usage(t, *u)
			}
		default:
			if strings.HasPrefix(a, "-") && a != "-" {
				return usage(t, cli.UsageError{Flag: "--ssh-keys", Word: a})
			}
			words = append(words, a)
		}
	}
	action := "list"
	if len(words) > 0 {
		action, words = words[0], words[1:]
	}
	user, project, list := ed.user, ed.project, ed.list
	whose, on := ed.whose()

	switch action {
	case "list":
		if len(words) > 0 || restricted {
			return usage(t, cli.UsageError{Flag: "--ssh-keys list", Word: append(words, "--restricted")[0]})
		}
		keys, odd, now, code, err := list()
		if err == errSaid {
			return 1
		}
		if err != nil {
			return failErr(err)
		}
		if code != 0 {
			return code
		}
		// What sshd may let a key in by and devopsy does not edit shows, never hides; and so does
		// a key listed that lets no one in.
		defer func() {
			for _, k := range keys {
				if why := k.NoWayIn(now); why != "" {
					ed.noWayWarning(k, why)
				}
			}
			for _, l := range odd {
				ed.oddWarning(l)
			}
		}()
		where := "~/.ssh/authorized_keys of its deploy user"
		if user != "" {
			where = "the door's, for project " + project
		}
		if len(keys) == 0 {
			say(whose + " has no authorized keys" + on)
			return 0
		}
		say(whose + "'s authorized keys" + on + " (" + where + "):")
		// One row each: its fingerprint, type, comment and options, in
		// columns, the comment and options quoted as they show (anyone with
		// the key chose them).
		g := &layout.Grid{}
		for _, k := range keys {
			fp, _ := k.Fingerprint()
			options := ""
			if k.Options != "" {
				options = "[" + k.Options + "]"
			}
			g.Rows = append(g.Rows, layout.Row{Cells: layout.Cells(fp, report.Copyable(strings.TrimPrefix(k.Type, "ssh-")), report.Copyable(k.Comment), report.Copyable(options))})
		}
		fmt.Print(g.String())
		return 0

	case "add":
		if len(words) != 1 {
			return usage(t, cli.WordsError("--ssh-keys", append([]string{action}, words...), "add", "<public key file>"))
		}
		var content []byte
		var err error
		if words[0] == "-" {
			content, err = io.ReadAll(os.Stdin)
		} else {
			content, err = os.ReadFile(words[0])
		}
		if err != nil {
			return failErr(err)
		}
		if strings.Contains(string(content), "PRIVATE KEY") {
			return fail(words[0] + " is a private key: add the public one (" + words[0] + ".pub)")
		}
		var key *remote.AuthorizedKey
		for _, line := range strings.Split(string(content), "\n") {
			k, err := remote.ParseAuthorizedKey(line)
			if err != nil {
				return failErr(err)
			}
			if k != nil {
				if key != nil {
					return fail(words[0] + " holds several keys: one at a time")
				}
				key = k
			}
		}
		if key == nil {
			return fail(words[0] + ": no public key in it")
		}
		if f := ed.unaddable(*key, words[0], restricted); f != nil {
			return failErr(f)
		}
		return ed.add(*key, restricted)

	case "remove":
		if len(words) != 1 || restricted {
			u := cli.WordsError("--ssh-keys", append([]string{action}, words...), "remove", removeWord)
			if len(words) == 1 {
				u.Word = "--restricted"
			}
			return usage(t, u)
		}
		keys, odd, now, code, err := list()
		if err == errSaid {
			return 1
		}
		if err != nil {
			return failErr(err)
		}
		if code != 0 {
			return code
		}
		// A word that names nothing would match every fingerprint, and an empty one every key
		// with no comment.
		want := strings.TrimPrefix(words[0], "SHA256:")
		if strings.TrimSpace(want) == "" {
			return usage(t, cli.UsageError{Flag: "--ssh-keys remove", Needs: removeWord})
		}
		// The word names keys by their fingerprint, its start or their comment, odd lines' keys
		// included: one fingerprint is one key, whatever lines hold it (a key and its certificate
		// among them), and a word naming two is refused. An odd line goes by its id alone, and a
		// key an odd line holds goes only once that line went: devopsy says no key went that sshd
		// still lets in.
		names := func(k remote.AuthorizedKey) (string, bool) {
			fp, _ := k.Fingerprint()
			return fp, strings.HasPrefix(strings.TrimPrefix(fp, "SHA256:"), want) || k.Comment == words[0]
		}
		var matches []remote.AuthorizedKey
		var lines []remote.OddLine
		var named []string
		for _, k := range keys {
			if fp, ok := names(k); ok {
				matches = append(matches, k)
				named = append(named, fp)
			}
		}
		for _, l := range odd {
			if l.ID == words[0] && remote.IsLineID(words[0]) {
				lines = append(lines, l)
			}
			if l.Key == nil {
				continue
			}
			if fp, ok := names(*l.Key); ok {
				named = append(named, fp)
			}
		}
		slices.Sort(named)
		named = slices.Compact(named)
		switch {
		case len(named)+min(len(lines), 1) > 1:
			return fail(words[0] + " matches several keys: give more of the fingerprint")
		case len(lines) > 0:
			return ed.removeLine(lines[0])
		case len(named) == 0:
			lists := "--ssh-keys"
			if user != "" {
				lists += " --for " + project
			}
			return failErr(&report.Failure{Msg: words[0] + " matches none of " + whose + "'s keys" + on, Remedies: []report.Remedy{remote.SeeHint(targetRef(t), "them", lists)}})
		}
		fp := named[0]
		var holding []remote.OddLine
		for _, l := range odd {
			if l.Key != nil {
				if f, _ := l.Key.Fingerprint(); f == fp {
					holding = append(holding, l)
				}
			}
		}
		if len(holding) > 0 && (user == "" || len(matches) == 0) {
			return failErr(ed.heldElsewhere(holding, fp, len(matches) > 0))
		}
		// The server checks too (KeysRemoveScript), under its lock, by the ways in read here. A
		// project user's last key goes: that is how its logins stop. A sync's key is no one's way
		// in, and nor is a key sshd lets no one in by.
		ways := remote.WaysIn(keys, now)
		gone := func(w remote.AuthorizedKey) bool {
			return slices.ContainsFunc(matches, func(m remote.AuthorizedKey) bool { return m.Blob == w.Blob })
		}
		if user == "" && slices.ContainsFunc(ways, gone) && !slices.ContainsFunc(ways, func(w remote.AuthorizedKey) bool { return !gone(w) }) {
			return fail(fp + " is " + t.Host + "'s last key: removing it would lock everyone out")
		}
		var buf bytes.Buffer
		code, err = ed.run(remote.KeysRemoveScript(user, targetRef(t)), strings.NewReader(remote.KeysRemoveInput(matches, ways)), &buf)
		if err == errSaid {
			return 1
		}
		if err != nil {
			return failErr(err)
		}
		if code != 0 {
			return code
		}
		what := "removed " + fp
		var comments []string
		for _, m := range matches {
			if m.Comment != "" && !slices.Contains(comments, m.Comment) {
				comments = append(comments, m.Comment)
			}
		}
		if len(comments) > 0 {
			what += " (" + strings.Join(comments, ", ") + ")"
		}
		say(what + " from " + whose + "'s keys" + on + " (" + report.OnOneLine(buf.String()) + ")")
		return 0

	}
	u := cli.UsageError{Flag: "--ssh-keys", Word: action}
	if action == "generate" {
		u.Remedies = []report.Remedy{report.Hint("--ssh-keys-generate makes a key")}
	}
	return usage(t, u)
}

// runSSHKeysGenerate implements devopsy [@<server>] --ssh-keys-generate [<name>] [--out
// <file>] [--for <project>] [--restricted]: an ed25519 pair made with ssh-keygen on the
// operator's machine, the private key staying where it was made. --restricted makes a machine's
// key, with no passphrase; a person's is asked for one by ssh-keygen itself at a terminal.
// Without a target nothing is sent; with one (t) its public half is added as --ssh-keys add
// does, to the deploy user's keys or with --for a project user's, and a pair whose add fails is
// removed: its name is free for the next try.
func runSSHKeysGenerate(t *remote.Target, args []string) int {
	name, out, restricted := "", "", false
	var keys keyEditor
	if t != nil {
		keys = newKeyEditor(t, "--ssh-keys-generate", args)
	}
	// unforced is the command as typed but its --for, for a refusal's fix.
	unforced := []string{"--ssh-keys-generate"}
	for i := 0; i < len(args); i++ {
		switch a := args[i]; a {
		case "--out":
			if i+1 >= len(args) {
				return usage(t, cli.UsageError{Flag: "--ssh-keys-generate --out", Needs: "<file>"})
			}
			i++
			out = args[i]
			unforced = append(unforced, a, remote.QuoteWord(out))
		case "--restricted":
			restricted = true
			unforced = append(unforced, a)
		case "--for":
			if t == nil {
				return usage(nil, cli.UsageError{Flag: "--ssh-keys-generate " + vocab.NoTarget, Word: a, Details: []string{a + " adds the key to a server: its address first, before --ssh-keys-generate"}})
			}
			if u := keys.takeFor("--ssh-keys-generate", args, &i); u != nil {
				return usage(t, *u)
			}
		default:
			switch {
			case strings.HasPrefix(a, "-") || name != "":
				return usage(t, cli.UsageError{Flag: "--ssh-keys-generate", Word: a})
			case !validKeyName(a):
				return usage(t, cli.UsageError{Flag: "--ssh-keys-generate", Word: a, Details: []string{keyNameRule}})
			}
			name = a
			unforced = append(unforced, a)
		}
	}
	if name == "" {
		name = defaultKeyName(keys.user, restricted)
		if name == "" {
			return usage(t, cli.UsageError{Flag: "--ssh-keys-generate", Needs: "<name>"})
		}
	}
	// A project user's login names that user's key, which goes to its keys: one with a target
	// goes there or nowhere, never to the deploy user's or another project user's.
	// Its fix runs as the deploy user, who alone edits a project user's keys.
	if t != nil && door.IsProjectUser(name) && keys.user != name {
		project := door.ProjectOfUser(name)
		deploy, holds := deployAddress(t)
		return usage(t, cli.UsageError{Flag: "--ssh-keys-generate", Word: name,
			Details: []string{name + " is project " + project + "'s user, and its key goes to that user's keys"},
			Remedies: []report.Remedy{asDeployUser(report.Fix, deploy, "make it --for "+project, strings.Join(append(unforced, "--for", project), " "), holds...),
				madeWithout(report.Fix, "make it "+vocab.NoTarget, strings.Join(unforced[1:], " "))}})
	}
	comment := name
	if !restricted {
		host, _ := os.Hostname()
		comment = keyComment(name, operatorLogin(), host)
	}
	// The server's host as the address names it, which --ssh-config's files for a project user
	// there are named by (remote.KeyFiles).
	host := ""
	if t != nil {
		_, host, _ = remote.SSHDestination(t.Host)
	}
	outTyped := out != ""
	if !outTyped {
		home, err := os.UserHomeDir()
		if err != nil {
			return failErr(err)
		}
		out = filepath.Join(home, ".ssh", name)
	}
	if _, err := os.Lstat(out); err == nil {
		f := &report.Failure{Msg: out + " exists"}
		if t != nil {
			f.Remedies = []report.Remedy{report.Fix("add that key instead:", "devopsy @"+targetRef(t)+" "+keysAdd(keys.project, out+".pub", restricted))}
		}
		// A person's pair for this server alone, which --ssh-config gives the project user here
		// first, unless that one is there too. The path is written whole: a quoted ~ copied
		// would make a directory named ~.
		if keys.user != "" && !outTyped && !restricted {
			if own := filepath.Join(filepath.Dir(out), remote.KeyFiles(keys.user, host)[0]); !exists(own) {
				f.Remedies = append(f.Remedies, report.Fix("make a key for this server alone:", "devopsy @"+targetRef(t)+" "+keys.command+" --out "+remote.QuoteWord(own)))
			}
		}
		f.Remedies = append(f.Remedies, report.Fix("make it under another name, or with --out and another file"))
		return failErr(f)
	}
	if err := os.MkdirAll(filepath.Dir(out), 0o700); err != nil {
		return failErr(err)
	}
	// A person's key at a terminal: ssh-keygen asks for its passphrase itself, at that terminal
	// whatever SSH_ASKPASS_REQUIRE says, so it never passes through devopsy. Anywhere else devopsy
	// chooses none. An askpass program is never asked: ssh-keygen takes an empty answer from one
	// that failed or was cancelled, a key with no passphrase made without a word.
	asked := !restricted && atTerminal()
	keygen := []string{"-q", "-t", "ed25519", "-C", comment, "-f", out}
	if !asked {
		keygen = append(keygen, "-N", "")
	}
	cmd := exec.Command("ssh-keygen", keygen...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, os.Stderr, os.Stderr
	if asked {
		report.Say(report.InfoLevel, "ssh-keygen asks for the key's passphrase, empty for none", []string{"with a passphrase, ssh asks for it at every session, unless ssh-agent holds the key"})
		cmd.Stdin = os.Stdin
		cmd.Env = append(os.Environ(), "SSH_ASKPASS_REQUIRE=never")
	}
	if err := cmd.Run(); err != nil {
		return failErr(fmt.Errorf("ssh-keygen: %w", err))
	}
	pub, err := os.ReadFile(out + ".pub")
	if err != nil {
		return failErr(err)
	}
	k, err := remote.ParseAuthorizedKey(string(pub))
	if err != nil || k == nil {
		return fail(out + ".pub: not a public key")
	}
	fp, _ := k.Fingerprint()
	made := "made " + out + " and " + out + ".pub, " + fp + " (" + k.Comment + ")"
	if !asked {
		made += ", without a passphrase"
	}
	ci := report.Hint("for CI, store the private key as a protected file variable, and give it to devopsy in the job with --ssh-option IdentityFile=\"$DEVOPSY_SSH_KEY\"")
	if t == nil {
		// Where its public key goes, the server unknown (asDeployUser's placeholder): a project
		// user's keys for a name that is its login or CI's for it (keyProject), else the deploy
		// user's, a machine's then perhaps one project's CI's, by the project's placeholder.
		var hints []report.Remedy
		pub := out + ".pub"
		switch project := keyProject(name); {
		case project != "" && restricted:
			hints = []report.Remedy{asDeployUser(report.Hint, "", deployUserAdds+" to "+door.UserOf(project)+"'s keys, for "+project+"'s CI", keysAdd(project, pub, true)), ci}
		case project != "":
			user := door.UserOf(project)
			then := report.Offer(report.Hint, "then, to log in as "+user+" with this key, print the lines for ~/.ssh/config:", asUserCommand("", user, "--ssh-config"))
			if !configKeyFile(user, "", out) {
				then = toldOnly(user, "")
			}
			hints = []report.Remedy{asDeployUser(report.Hint, "", deployUserAdds, keysAdd(project, pub, false)), then}
		case restricted:
			hints = []report.Remedy{asDeployUser(report.Hint, "", deployUserAdds+" on each server", keysAdd("", pub, true)),
				asDeployUser(report.Hint, "", "or, for one project's CI, the server's admin adds it to the project user's keys instead", keysAdd(report.ProjectPlaceholder.Word, pub, true), report.ProjectPlaceholder), ci}
		default:
			hints = append([]report.Remedy{asDeployUser(report.Hint, "", deployUserAdds+" on each server", keysAdd("", pub, false))}, offeredWhenTold(out)...)
		}
		report.Say(report.InfoLevel, made, nil, hints...)
		return 0
	}
	if code := keys.add(*k, restricted); code != 0 {
		// Nothing was authorized, or nothing is known to be: the pair goes either way, and a
		// key authorized all the same has no private half left to log in with.
		os.Remove(out)
		os.Remove(out + ".pub")
		return code
	}
	var hints []report.Remedy
	switch {
	case restricted:
		hints = append(hints, ci)
	case keys.user != "" && configKeyFile(keys.user, host, out):
		hints = append(hints, report.Hint("to log in as "+keys.user+" with this key, print the lines for ~/.ssh/config:", "devopsy @"+remote.AsUser(t.Host, keys.user)+" --ssh-config"))
	case keys.user != "":
		hints = append(hints, toldOnly(keys.user, host))
	default:
		hints = offeredWhenTold(out)
	}
	report.Say(report.InfoLevel, made, nil, hints...)
	return 0
}

// keyNameRe is a pair's name, its file's in ~/.ssh: a project user's login (door.UserOf), or
// another name, a dot allowed where a project's name has none, so a name with one is never a
// project user's (CI's, defaultKeyName). validKeyName adds the rest of the rule.
var keyNameRe = regexp.MustCompile(`^[a-z0-9]+([.-][a-z0-9]+)*$`)

// keyNameRule is a key's name's rule, for a usage error.
const keyNameRule = "a key's name: lowercase letters and digits, a dash or a dot between them, never ending in .pub"

// validKeyName says whether name may name a pair (keyNameRule): never one ending in .pub, the
// file ssh-keygen writes the public half of the pair named without it to, asking nothing.
func validKeyName(name string) bool {
	return keyNameRe.MatchString(name) && !strings.HasSuffix(name, ".pub")
}

// configKeyFile says whether path is a file --ssh-config gives user's Match block on host
// (remote.KeyFiles, in ~/.ssh under os.UserHomeDir()), on any host with host "".
func configKeyFile(user, host, path string) bool {
	home, err := os.UserHomeDir()
	at, _ := filepath.Abs(path)
	if err != nil || filepath.Dir(at) != filepath.Join(home, ".ssh") {
		return false
	}
	base := filepath.Base(at)
	if host == "" {
		return base == user || strings.HasPrefix(base, user+"@")
	}
	return slices.Contains(remote.KeyFiles(user, host), base)
}

// toldOnly is the hint for user's key at a path --ssh-config does not look for on host ("" for
// any): ssh offers it only through an IdentityFile line of its own.
func toldOnly(user, host string) report.Remedy {
	at, holds := report.HostPlaceholder.Or(host)
	files := "~/.ssh/" + strings.Join(remote.KeyFiles(user, at), " and ~/.ssh/")
	return report.Hint(report.Naming("ssh offers it as "+user+" only when told: add an IdentityFile line for it to "+user+"'s Match block, since --ssh-config looks only for "+files, holds...))
}

// defaultKeyName is the name of a pair made for user, a project user's ("" for the deploy
// user's own), when none is given: CI's with restricted, devopsy.ci or devopsy-<project>.ci, a
// person's with --for alone, the project user's own name; "" with neither, a name then being
// required. A CI key's name has a dot, which no project user's login has: it never takes the
// file --ssh-config reads as a person's.
func defaultKeyName(user string, restricted bool) string {
	switch {
	case restricted && user != "":
		return user + ciSuffix
	case restricted:
		return "devopsy" + ciSuffix
	}
	return user
}

// ciSuffix ends CI's default names (defaultKeyName).
const ciSuffix = ".ci"

// keyProject is the project whose user's keys a pair named name goes to: that user's login, or
// CI's default name for it (defaultKeyName); "" for any other name.
func keyProject(name string) string {
	if user := strings.TrimSuffix(name, ciSuffix); door.IsProjectUser(user) {
		return door.ProjectOfUser(user)
	}
	return ""
}

// keyComment is a person's key's comment, its name then the login and host it was made by, as
// ssh-keygen's own default names them, so two people's keys of one name list apart; the name
// alone when either is missing or holds a space or a control character.
func keyComment(name, login, host string) string {
	odd := func(s string) bool {
		return s == "" || strings.ContainsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })
	}
	if odd(login) || odd(host) {
		return name
	}
	return name + " " + login + "@" + host
}

// deployUserAdds is how a public key made without a target is authorized: the server's admin
// adds it as the deploy user, whose keys alone add one.
const deployUserAdds = "it cannot log in yet: as the deploy user, the server's admin adds the public key"

// offeredWhenTold are the hints for a person's pair for the deploy user at out: ssh offers it only
// when told, by an IdentityFile line or an agent, unless it is ssh's own default file
// (~/.ssh/id_ed25519, the type made here). --ssh-config names no IdentityFile for the deploy user.
func offeredWhenTold(out string) []report.Remedy {
	at, _ := filepath.Abs(out)
	if home, err := os.UserHomeDir(); err == nil && at == filepath.Join(home, ".ssh", "id_ed25519") {
		return nil
	}
	return []report.Remedy{report.Hint("ssh offers it only when told: add an IdentityFile line for it to the server's Host block in ~/.ssh/config, or add it to ssh-agent:", "ssh-add "+remote.QuoteWord(out))}
}

// keyWays are the ways to a key for project's user, for a site to say, after one of its own
// with more (the first then starting with "or", the deploy user's address then the reader's):
// a key made and added as the deploy user (asDeployUser, by deploy, which holds holds), or a
// key made without a target, which the server's admin adds (madeWithout).
func keyWays(project, deploy string, holds []report.Placeholder, more bool) []report.Remedy {
	user := door.UserOf(project)
	key := "make a key for " + user + " and add it, as the deploy user"
	if more {
		key = "or make a key for " + user + " and add it"
	}
	return []report.Remedy{asDeployUser(report.Hint, deploy, key, "--ssh-keys-generate --for "+project, holds...), madeWithout(report.Hint, "or make a key "+vocab.NoTarget, user)}
}

// madeWithout is kind offering a key made without a target, named name (and more of
// --ssh-keys-generate's words), under text: the server's admin then adds it.
func madeWithout(kind func(string, ...string) report.Remedy, text, name string) report.Remedy {
	return kind(text+", and the server's admin then adds it:", "devopsy --ssh-keys-generate "+name)
}

// asUserAt is the server's address as user (remote.AsUser), on the server host reaches (an
// SSH destination, Target.Host's form), its host's placeholder in its place when "", and the
// placeholders it holds.
func asUserAt(host, user string) (string, []report.Placeholder) {
	h, holds := report.HostPlaceholder.Or(host)
	return remote.AsUser(h, user), holds
}

// asUserCommand is the command devopsy @<user>@<host>: args (asUserAt).
func asUserCommand(host, user, args string) report.Offered {
	at, holds := asUserAt(host, user)
	return report.Cmd("devopsy @"+at+" "+args, holds...)
}

// asDeployUser is kind (report.Fix or report.Hint) offering way, a devopsy command run as the
// deploy user (command, what follows the address, holding holds): by deploy, that user's
// address on the server, or with no server known ("") by the server's placeholder
// (report.Offer).
func asDeployUser(kind func(string, ...string) report.Remedy, deploy, way, command string, holds ...report.Placeholder) report.Remedy {
	return report.Offer(kind, way+":", remote.ServerCommand(deploy, command).Holding(holds...))
}

// userKeyHint is the hint, under way, of a person's public key added to project's user by the
// deploy user's address deploy ("" for its placeholder), the file by its placeholder: the
// operator names the file.
func userKeyHint(deploy, project, way string) report.Remedy {
	return asDeployUser(report.Hint, deploy, way, "--ssh-keys --for "+project+" add "+report.PublicKeyFilePlaceholder.Word, report.PublicKeyFilePlaceholder)
}

// keysAdd is --ssh-keys add's words for the public key file pub, a project's user's keys with
// project, and restricted: what follows the address.
func keysAdd(project, pub string, restricted bool) string {
	words := "--ssh-keys"
	if project != "" {
		words += " --for " + project
	}
	words += " add " + remote.QuoteWord(pub)
	if restricted {
		words += " --restricted"
	}
	return words
}

// deployAddress is the deploy user's address on t's server, for a hint: t as typed unless it
// logs in as a project user (its login, else ssh -G's); then the server by the deploy user's
// login (remote.DefaultLogin), its placeholder when none is known, with the placeholders it
// holds.
func deployAddress(t *remote.Target) (string, []report.Placeholder) {
	user, _, _ := remote.SSHDestination(t.Host)
	var effective map[string]string
	if user == "" || door.IsProjectUser(user) {
		effective, _ = remote.SSHEffective(remote.WithoutUser(t.Host))
	}
	if user == "" {
		user = effective["user"]
	}
	if !door.IsProjectUser(user) {
		return targetRef(t), nil
	}
	if login := remote.DefaultLogin(t.Host, effective, operatorLogin()); login != "" {
		return remote.AsUser(t.Host, login), nil
	}
	return remote.AsUser(t.Host, report.DeployUserPlaceholder.Word), []report.Placeholder{report.DeployUserPlaceholder}
}

// targetRef is how the user named the target, for usage lines and
// hints of commands that need no checkout (--status, --log, --vars): its
// alias, else its resolved address. A hint to release, roll back or sync
// is remote.HintAddress's: an alias only with source:. The same as every
// session carries for its server's hints (remote.TypedAddress).
func targetRef(t *remote.Target) string { return remote.TypedAddress(t) }

// refuseProjectUser says a session asked as a project user (remote.AskedAsProjectUser, the
// deploy user's name in out) was refused (projectUserRefusal).
func refuseProjectUser(t *remote.Target, out, action, command string) {
	report.Fail(projectUserRefusal(t, out, action, command))
}

// projectUserRefusal is the refusal of a session asked as a project user, the action it asked
// for being the deploy user's alone, with the command again as the deploy user: only the server
// knows that user's name (out, the record's, else its devopsy's owner), and the host is the one
// typed; with no name, its placeholder. A reader without the deploy user's login has the admin
// run it.
func projectUserRefusal(t *remote.Target, out, action, command string) *report.Failure {
	login, _, ok := strings.Cut(t.Host, "@")
	if !ok {
		login = "this login"
	}
	deploy, holds := strings.TrimSpace(out), []report.Placeholder(nil)
	if !remote.LoginName(deploy) {
		deploy, holds = report.DeployUserPlaceholder.Word, []report.Placeholder{report.DeployUserPlaceholder}
	}
	return &report.Failure{Msg: login + " is a project user, and only the server's deploy user may " + action, Remedies: []report.Remedy{
		report.Offer(report.Fix, "run it as the deploy user:", asUserCommand(t.Host, deploy, command).Holding(holds...)),
		report.Fix("without the deploy user's login, ask the server's admin to run it")}}
}
