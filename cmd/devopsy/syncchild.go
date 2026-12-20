package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/uids"
)

// syncRequest is what the parent's push asks of the child across servers, one per
// session, as JSON in the session's command (SSH_ORIGINAL_COMMAND under the sync key's
// forced command, --sync-child): exactly one of Exec, Receive and Spool.
type syncRequest struct {
	// Exec is devopsy's arguments in the child's release: --sync-services list, wipe
	// (a reset's only) or import <service> [last], or --util-image.
	Exec []string `json:"exec,omitempty"`
	// Receive is the rsync of one entry or volume from the parent's daemon, over the
	// session's own stdin and stdout.
	Receive *syncReceive `json:"receive,omitempty"`
	// Spool is a custom service whose export the session's stdin carries into the
	// child's spool for it.
	Spool string `json:"spool,omitempty"`
	// Beat is the heartbeat's seconds (remote.HeartbeatEnv), the push's own.
	Beat int `json:"beat,omitempty"`
	// Command is the operator's command (remote.CommandEnv), for the hints the child's
	// devopsy says, taken only as a session's is (remote.SessionFrom).
	Command string `json:"command,omitempty"`
}

// syncReceive is a Receive request: one entry of mnt or one named volume by its key, which
// the child's labels name; whether the entry is a file on the parent, which the child's own
// entry decides where it has one; whether it is the copy's last write.
type syncReceive struct {
	Entry  string `json:"entry,omitempty"`
	Volume string `json:"volume,omitempty"`
	File   bool   `json:"file,omitempty"`
	Last   bool   `json:"last,omitempty"`
}

// runSyncChild is --sync-child <id> <base> <to> [reset], a sync key's forced command on
// the child's server (remote.SyncKeyLine): while sync id is open in the environment at
// base, it does one of that sync's requests (syncRequest), building the script itself
// from the child's own facts (its release, its labels, its spool's name), never running
// one the parent sent. to is the child's address, for hints; reset says the sync is one
// (its wipe allowed). The gate it checks is in the environment's tree, its user's, so a
// key does nothing that user cannot do already.
func runSyncChild(args []string) int {
	// The session's token, made here and said first, as a session's head does: sshd's session runs
	// no head, and the push's reader of this session proves this devopsy's lines, and those of the
	// devopsy its script runs, by it.
	token, err := report.NewToken()
	if err != nil {
		return failErr(fmt.Errorf("this server made no token for the sync's session: nothing ran: %w", err))
	}
	if err := report.Announce(os.Stderr, token); err != nil {
		return failErr(err)
	}
	proveWith(token)
	if len(args) < 3 || len(args) > 4 || (len(args) == 4 && args[3] != "reset") {
		return usage(nil, cli.WordsError(remote.SyncChildFlag, args, "<id>", "<base>", "<to>", "[reset]"))
	}
	id, base, to, reset := args[0], args[1], args[2], len(args) == 4
	if err := remote.CheckSyncChild(id, base, to); err != nil {
		return failErr(err)
	}
	from, ok := syncOpen(base, id)
	if !ok {
		return fail("sync " + id + " is not open in " + base + ": its key does nothing now")
	}
	var req syncRequest
	dec := json.NewDecoder(strings.NewReader(os.Getenv("SSH_ORIGINAL_COMMAND")))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return failErr(fmt.Errorf("not a sync's request: %w", err))
	}
	toDir := path.Join(base, "current", ".devopsy")
	// The child's own release says its compose project, never the
	// session's environment.
	toProject := projectVar(path.Join(base, "current"), "COMPOSE_PROJECT_NAME")
	if toProject == "" {
		return fail(base + " has no current release")
	}
	env := map[string]string{
		remote.SyncIDEnv: id,
		// The sync's id is its invocation's: what the child's devopsy writes carries it, with
		// no by or run, which the holder's lines on this server give.
		remote.OpEnv:             id,
		remote.SyncFromTargetEnv: from,
		remote.SyncToTargetEnv:   to,
		remote.SyncWatchEnv:      "1",
		remote.InheritPendingEnv: remote.SyncInheritPath(base, id),
	}
	if reset {
		env[remote.SyncResetEnv] = "1"
	}
	// The child's address for its devopsy's hints: the key's own, never the request's.
	// sshd's clean environment brings neither it nor the operator's command, which the
	// request carries, checked as a session's is and only ever a hint's command.
	maps.Copy(env, childAddress(to, to, toProject))
	if c := remote.SessionFrom(func(k string) string {
		if k == remote.CommandEnv {
			return req.Command
		}
		return ""
	}).Command; c != "" {
		env[remote.CommandEnv] = c
	}
	if req.Beat > 0 && req.Beat <= 300 {
		env[remote.HeartbeatEnv] = strconv.Itoa(req.Beat)
	}
	if req.Receive != nil && len(req.Exec) == 0 && req.Spool == "" {
		return receiveOne(req.Receive, id, base, toDir, toProject, env, reset)
	}
	script, err := syncChildScript(req, id, base, toDir, toProject, env, reset)
	if err != nil {
		return failErr(err)
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		return failErr(err)
	}
	// The devopsy an exec's script runs proves its lines with the session's token (provenShell);
	// a spool's cat gets none.
	shEnv := report.WithProof(os.Environ(), "")
	if len(req.Exec) > 0 {
		script, shEnv = provenShell(script)
	}
	return failErr(syscall.Exec(sh, []string{"sh", "-c", script}, shEnv))
}

// provenShell is script, a script of devopsy's own whose stderr is the session's, and the
// environment to run it with: the session's token in it (proofEnv), which the script takes out
// first (remote.ProofTaken), so the devopsy it calls proves its lines as the head's function's
// calls do and nothing else it runs gets the token.
func provenShell(script string) (string, []string) {
	return remote.ProofTaken() + script, proofEnv(os.Environ())
}

// syncChildScript is the script for req, built from the child's facts.
func syncChildScript(req syncRequest, id, base, toDir, toProject string, env map[string]string, reset bool) (string, error) {
	n := 0
	for _, set := range []bool{len(req.Exec) > 0, req.Receive != nil, req.Spool != ""} {
		if set {
			n++
		}
	}
	if n != 1 {
		return "", errors.New("not a sync's request: one of exec, receive and spool")
	}
	switch {
	case len(req.Exec) > 0:
		if !syncExecAllowed(req.Exec, reset) {
			return "", fmt.Errorf("not a sync's request: %q", req.Exec)
		}
		if len(req.Exec) >= 3 && req.Exec[1] == "import" {
			if err := childHas(toDir, toProject, env, func(c childService) bool { return c.Name == req.Exec[2] && c.Copy == cli.CopyCustom }); err != nil {
				return "", err
			}
		}
		return remote.SyncExecScript(toDir, toProject, env, req.Exec), nil
	case req.Spool != "":
		if !door.Word.MatchString(req.Spool) {
			return "", fmt.Errorf("not a service: %q", req.Spool)
		}
		if err := childHas(toDir, toProject, env, func(c childService) bool { return c.Name == req.Spool && c.Copy == cli.CopyCustom }); err != nil {
			return "", err
		}
		return "umask 077; exec cat > " + remote.Quote(remote.StreamSpool(base, req.Spool, id)) + "\n", nil
	}
	return "", errors.New("not a sync's request: one of exec, receive and spool")
}

// receivePlan is what a receive writes and how, from the child's own list: the entry or
// volume, its mount, and rsync's words after RsyncCopy (owners, in place, from, into). An
// entry's kind is the child's where it has the entry (file says the parent's, for one it
// has not yet), so the parent's word never turns the child's directory into a file.
type receivePlan struct {
	what, entry, mount string
	file               bool
	args               []string
}

func planReceive(r *syncReceive, child []childService, m uids.Map, mnt, toProject string, reset bool) (receivePlan, error) {
	var dirs, vols []string
	for _, c := range child {
		dirs = append(dirs, c.Dirs...)
		vols = append(vols, c.Volumes...)
	}
	switch {
	case (r.Entry == "") == (r.Volume == ""):
		return receivePlan{}, errors.New("not a sync's request: one entry or one volume")
	case r.Volume != "":
		if !door.Word.MatchString(r.Volume) || !slices.Contains(vols, r.Volume) || r.File {
			return receivePlan{}, fmt.Errorf("the child's labels name no volume %q", r.Volume)
		}
		return receivePlan{what: "volume " + r.Volume, mount: toProject + "_" + r.Volume + ":/vol/" + r.Volume,
			args: append(m.RsyncArgs(), remote.ReceiveFrom+r.Volume+"/", "/vol/"+r.Volume+"/")}, nil
	}
	e := r.Entry
	if !door.Word.MatchString(e) || !slices.Contains(dirs, e) {
		return receivePlan{}, fmt.Errorf("the child's labels name no entry %q", e)
	}
	file := r.File
	// A reset's claim wipes the child's entries before the first write: what it has now goes.
	if fi, err := os.Lstat(filepath.Join(mnt, e)); err == nil && !reset {
		if fi.Mode()&os.ModeSymlink != 0 {
			return receivePlan{}, fmt.Errorf("mnt/%s is a symbolic link: nothing copied", e)
		}
		if file != !fi.IsDir() {
			return receivePlan{}, fmt.Errorf("mnt/%s is a %s here and a %s on the parent: nothing copied", e, kindWord(!fi.IsDir()), kindWord(file))
		}
	}
	p := receivePlan{what: "mnt/" + e, entry: e, file: file, mount: filepath.Join(mnt, e) + ":/mnt/" + e}
	if o := childOwners(child)[e]; o != "" {
		// The child's owner for every file written (its labels, from its list).
		p.args = append(p.args, "--chown="+o)
	} else {
		// Else the parent's owners mapped to the child's own uids: rsync refuses
		// the maps with --chown.
		p.args = append(p.args, m.RsyncArgs()...)
	}
	if file {
		// A file: its module serves it alone, into the file mounted, in place (a
		// container bind-mounts the file's inode).
		p.args = append(p.args, "--inplace", remote.ReceiveFrom+e+"/"+e, "/mnt/"+e)
	} else {
		p.args = append(p.args, remote.ReceiveFrom+e+"/", "/mnt/"+e+"/")
	}
	return p, nil
}

// receiveRun is docker's words for a receive as the container c, labeled for its holder,
// which removes it by them.
func receiveRun(c container, plan receivePlan) []string {
	return slices.Concat([]string{"run", "--rm", "-i"}, c.runArgs(), []string{"--network", "none", "-v", plan.mount, remote.UtilImage, "sh", "-c", receiveScript},
		remote.RsyncCopy, plan.args)
}

func kindWord(file bool) string {
	if file {
		return "file"
	}
	return "directory"
}

// receiveOne copies one entry or volume of sync id from the parent's daemon over this
// session's stdin and stdout (remote.ReceiveShim), into the child at base: claimed first,
// with a reset's wipe at its first write, the entry made as the child has it or the parent
// says, mounted alone so nothing the daemon serves can replace it, and the copy ended once
// the holder decided. With Last, it records the copy done.
func receiveOne(r *syncReceive, id, base, toDir, toProject string, env map[string]string, reset bool) int {
	// Signals of the session's end never stop the watchdog before the copy does.
	signal.Ignore(syscall.SIGHUP, syscall.SIGPIPE)
	mnt, err := filepath.EvalSymlinks(path.Join(toDir, "mnt"))
	if err != nil {
		return failErr(fmt.Errorf("the child's mnt: %w", err))
	}
	child, m, err := childListAt(toDir, toProject, env)
	if err != nil {
		return failErr(err)
	}
	plan, err := planReceive(r, child, m, mnt, toProject, reset)
	if err != nil {
		return failErr(err)
	}
	if err := ensureUtilImage(context.Background()); err != nil {
		return failErr(err)
	}
	wipe := ""
	if reset {
		wipe = remote.SyncExecScript(toDir, toProject, env, []string{cli.SyncServicesFlag, "wipe"})
	}
	// Its stdout to stderr, and no stdin: the session's carry rsync's protocol alone.
	script, shEnv := provenShell(remote.SyncClaimScript(base, id, r.Volume, toProject, wipe))
	claim := exec.Command("sh", "-c", script)
	claim.Stdout, claim.Stderr, claim.Env = os.Stderr, os.Stderr, shEnv
	if err := claim.Run(); err != nil {
		return 1
	}
	started := filepath.Join(base, remote.SyncStartedFile)
	mine := func() bool { _, ok := gateOf(started, id); return ok }
	if !mine() {
		return fail("the child's side decided already: " + plan.what + " not copied")
	}
	if plan.entry != "" {
		if err := readyEntry(mnt, tarEntry{name: plan.entry, file: plan.file}); err != nil {
			return failErr(err)
		}
	}
	report.Info("rsync " + plan.what)
	c := newContainer("sync", toProject, id+"-receive", remote.SyncTask(id))
	run := receiveRun(c, plan)
	trace(append([]string{"docker"}, run...))
	cmd := exec.Command("docker", run...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = dockerEnv("docker", os.Environ())
	// Once the holder decided (its record gone, or another sync's), nothing may be
	// written: the copy's container goes.
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			case <-time.After(time.Second):
				if !mine() {
					_ = exec.Command("docker", "rm", "-f", c.name).Run()
					return
				}
			}
		}
	}()
	err = cmd.Run()
	close(done)
	if err != nil {
		if exitCode(err) != remote.RsyncVanished {
			return fail(plan.what + " " + remote.HalfCopiedNotice)
		}
		report.Warn("rsync " + plan.what + ": " + remote.RsyncVanishedNotice)
	}
	if r.Last {
		// Appended to the record, never created: once the holder took it, the copy is
		// not this sync's to complete.
		f, err := os.OpenFile(started, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil || !mine() {
			return fail("the child's side decided already: the copy does not count")
		}
		_, err = f.WriteString(remote.DoneLine(id) + "\n")
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return failErr(fmt.Errorf("recording the copy done: %w", err))
		}
	}
	return 0
}

// syncExecAllowed says whether args are one of the devopsy calls a sync makes in the
// child: --sync-services list, wipe on a reset, import <service> [last], --util-image.
func syncExecAllowed(args []string, reset bool) bool {
	switch {
	case len(args) == 1:
		return args[0] == remote.UtilImageFlag
	case args[0] != cli.SyncServicesFlag:
		return false
	case len(args) == 2:
		return args[1] == "list" || (args[1] == "wipe" && reset)
	case len(args) == 3 || (len(args) == 4 && args[3] == "last"):
		return args[1] == "import" && door.Word.MatchString(args[2])
	}
	return false
}

// childListAt is the child's --sync-services list, run here as a sync's request would,
// and its own uids (listUIDs).
func childListAt(toDir, toProject string, env map[string]string) ([]childService, uids.Map, error) {
	var out bytes.Buffer
	script, shEnv := provenShell(remote.SyncExecScript(toDir, toProject, env, []string{cli.SyncServicesFlag, "list"}))
	cmd := exec.Command("sh", "-c", script)
	cmd.Stdout, cmd.Stderr, cmd.Env = &out, errOut, shEnv
	if err := cmd.Run(); err != nil {
		return nil, uids.Map{}, fmt.Errorf("listing the child's services: %w", err)
	}
	services, _, _ := parseChildServices(out.String())
	m, err := parseChildUIDs(out.String())
	return services, m, err
}

// childHas refuses unless a service of the child's list is one ok takes.
func childHas(toDir, toProject string, env map[string]string, ok func(childService) bool) error {
	child, _, err := childListAt(toDir, toProject, env)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(child, ok) {
		return errors.New("the child's labels name no such custom service")
	}
	return nil
}

// syncOpen says whether sync id is open in the environment at base, and from where:
// its gate is there (remote.SyncOpenFile), or its record (remote.SyncStartedFile), which
// the first write renamed the gate to; the record taken (the holder decided) or another
// sync's, it is not.
func syncOpen(base, id string) (from string, ok bool) {
	if from, ok := gateOf(filepath.Join(base, remote.SyncOpenFile(id)), id); ok {
		return from, true
	}
	return gateOf(filepath.Join(base, remote.SyncStartedFile), id)
}

// receiveSession is one receive on the child at to, the session's stdout into the daemon's
// stdin and the daemon's stdout into the session's stdin: nothing of devopsy's writes to
// either, and either end's exit ends the other's input. The session's first byte, its rsync's,
// comes only once the child claimed its gate: changing then.
func receiveSession(ctx context.Context, to, id string, it syncReceive, changing func()) error {
	ssh := remote.SSHCommandContext(ctx, childSSHArgs(to, syncRequest{Receive: &it}, "ClearAllForwardings=yes")...)
	serve := daemonServe(ctx, id)
	served := dockerSaying(serve, "docker", os.Environ())
	toDaemon, fromSSH, err := os.Pipe()
	if err != nil {
		return err
	}
	toSSH, fromDaemon, err := os.Pipe()
	if err != nil {
		toDaemon.Close()
		fromSSH.Close()
		return err
	}
	stderr := childErr()
	defer stderr.Flush()
	ssh.Stdin, ssh.Stdout, ssh.Stderr = toSSH, fromSSH, stderr
	serve.Stdin, serve.Stdout = &firstByte{r: toDaemon, on: changing}, fromDaemon
	startErr := ssh.Start()
	if startErr == nil {
		if startErr = serve.Start(); startErr != nil {
			_ = ssh.Process.Kill()
			_ = ssh.Wait()
		}
	}
	// The daemon's stdin is read by exec's copy, until the session's end: kept open until then.
	defer toDaemon.Close()
	for _, f := range []*os.File{fromSSH, toSSH, fromDaemon} {
		f.Close()
	}
	if startErr != nil {
		return startErr
	}
	err = ssh.Wait()
	if serr := served(serve.Wait()); err == nil && serr != nil && ctx.Err() == nil {
		err = fmt.Errorf("the rsync daemon: %w", serr)
	}
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		// The child's side says which entry when rsync fails; cut by the session's end,
		// it says nothing.
		report.Info("the copy into " + to + " was cut: an entry " + remote.HalfCopiedNotice)
		return interrupted(ctx, err)
	}
	return fmt.Errorf("copying into %s: %w", to, err)
}

// firstByte reads r, calling on once its first byte came.
type firstByte struct {
	r    io.Reader
	on   func()
	once sync.Once
}

func (f *firstByte) Read(b []byte) (int, error) {
	n, err := f.r.Read(b)
	if n > 0 {
		f.once.Do(f.on)
	}
	return n, err
}

// daemonServe is a sync's daemon serving one connection on the command's stdin and stdout.
// Its stderr is the session's (errOut).
func daemonServe(ctx context.Context, id string) *exec.Cmd {
	c := exec.CommandContext(ctx, "docker", append([]string{"exec", "-i", id}, door.DaemonServe...)...)
	c.Env = dockerEnv("docker", os.Environ())
	return c
}

// daemonListing asks a sync's daemon for its modules, which proves its settings there. Its
// request sits in a pipe filled before it starts: written by devopsy after, to a docker exec
// that ended first, it would raise SIGPIPE, which the push takes for its session's end.
func daemonListing(ctx context.Context, id string) (*exec.Cmd, error) {
	in, err := filledPipe("@RSYNCD: 31.0\n\n")
	if err != nil {
		return nil, err
	}
	c := daemonServe(ctx, id)
	c.Stdin = in
	return c, nil
}

// cleanEnvKeys are what the child's devopsy gets of the parent's
// environment on the same server: the machine's, the sync's addresses
// and arguments, SyncWatchEnv (for the child's import), the operator's
// command and the invocation's id and claims (the activity's), the nested
// marker (a sync's hooks there write no line of what they run), and the
// host's root a development build reads (remote.HostRootEnv: the tests' host,
// where the activity log is), passed on, never the project's. The
// caller's environment wins over a project's .env, so the parent's
// secrets and compose project must not reach the child's commands.
var cleanEnvKeys = regexp.MustCompile(`^(PATH|HOME|USER|LOGNAME|LANG|LC_[A-Z]+|TERM|TZ|DOCKER_[A-Z_]+|DEVOPSY_VERBOSE|DEVOPSY_HOME|XDG_CONFIG_HOME|` + remote.CommandEnv + `|` + remote.SyncFromTargetEnv + `|` + remote.SyncToTargetEnv + `|` + remote.SyncToTypedEnv + `|` + remote.SyncToHintEnv + `|` + remote.SyncWatchEnv + `|` + remote.HeartbeatEnv + `|` + remote.SyncIDEnv + `|` + remote.SyncResetEnv + `|` + remote.OpEnv + `|` + remote.ByEnv + `|` + remote.RunEnv + `|` + remote.NestedEnv + `|` + remote.HostRootEnv + `)=`)

// childInheritEnv is the child's pending inherited variables' file
// (remote.InheritPendingEnv), from the child's directory the push knows:
// what the holder sets for everything it runs on the child, set for
// --sync-exec too, never for the parent's own reads.
func childInheritEnv() (key, value string) {
	base := os.Getenv(remote.SyncToBaseEnv)
	if base == "" {
		return "", ""
	}
	return remote.InheritPendingEnv, remote.SyncInheritPath(base, os.Getenv(remote.SyncIDEnv))
}

func cleanEnv(projectName string) []string {
	var env []string
	for _, kv := range os.Environ() {
		if cleanEnvKeys.MatchString(kv) {
			env = append(env, kv)
		}
	}
	if k, v := childInheritEnv(); k != "" {
		env = append(env, k+"="+v)
	}
	for k, v := range childAddress(childTyped(), childHint(), projectName) {
		env = append(env, k+"="+v)
	}
	// The session's token from memory, taken out of the environment at the start, only when it
	// came in the variable (sayProof: a push, a script of devopsy's own): the child's devopsy on
	// this server says its lines in the push's session, a --say among them proven. One a
	// project's file called, the token at a descriptor, hands on none: its words are the file's.
	return report.WithProof(append(env, "COMPOSE_PROJECT_NAME="+projectName), sayProof)
}

// childTyped and childHint are a sync's child, in a sync's own processes, as typed and as a
// hint names it (remote.SyncToTypedEnv, SyncToHintEnv), else as the sync names it
// (SyncToTargetEnv: across servers, the key's), "" outside a sync.
func childTyped() string {
	return cmp.Or(os.Getenv(remote.SyncToTypedEnv), os.Getenv(remote.SyncToTargetEnv))
}

func childHint() string {
	return cmp.Or(os.Getenv(remote.SyncToHintEnv), os.Getenv(remote.SyncToTargetEnv))
}

// childAddress is the child's address for its devopsy's hints (remote.AddressEnv,
// HintAddressEnv), the ones the push has for it, typed and hint: the session the push runs in
// is the parent's, and its address would name the parent. name is the child's compose name.
func childAddress(typed, hint, name string) map[string]string {
	if !remote.IsAddress(typed) || !remote.IsAddress(hint) {
		return nil
	}
	return map[string]string{remote.AddressEnv: typed, remote.HintAddressEnv: hint, remote.EnvironmentEnv: name}
}

// runSyncExec implements the hidden --sync-exec <args>...: devopsy args
// in the child's current release, as its project, stdin, stdout and stderr
// through: the push's look at the child's services, and its imports.
// Across servers over SSH, a request with the sync's key; on the same one with a
// clean environment.
func runSyncExec(args []string) int {
	toDir, toProject, err := syncEnv(cli.SyncExecFlag)
	if err != nil {
		return failErr(err)
	}
	if len(args) == 0 {
		return usage(nil, cli.WordsError(cli.SyncExecFlag, args, "<devopsy arguments>..."))
	}
	if to := os.Getenv(remote.SyncToEnv); to != "" {
		remote.Verbose = cli.VerboseLevel(os.Getenv(cli.VerboseEnv)) > 0
		// Its streams, the child's server's words, are its callers' to mark (childErr): ssh
		// becomes this process, so a cancel's signal reaches it.
		sshArgs := childSSHArgs(to, syncRequest{Exec: args}, "ClearAllForwardings=yes")
		cmd := remote.SSHCommand(sshArgs...)
		err := syscall.Exec(cmd.Path, cmd.Args, os.Environ())
		return failErr(err)
	}
	self, err := os.Executable()
	if err != nil {
		return failErr(err)
	}
	if err := os.Chdir(path.Dir(toDir)); err != nil {
		return failErr(err)
	}
	env := cleanEnv(toProject)
	// The working directory as the shell names it, current and not the
	// release it points to: compose's bind paths go through current.
	env = append(env, "PWD="+path.Dir(toDir))
	trace(append([]string{"devopsy"}, args...))
	err = syscall.Exec(self, append([]string{"devopsy"}, args...), env)
	return failErr(err)
}

// runSyncServices implements the hidden --sync-services, in the child's
// current release (its holder, and the push through --sync-exec):
//   - prepare: settles an earlier sync's files, ends what an import a
//     killed devopsy left may still write (its mark), checks a stream
//     service has the import to receive it, runs the data capability's
//     prepare child, then stops the child side's set (cli.DataStops);
//   - finish go|abort|partial: what the copy did to the data (the
//     holder decides from remote.SyncStartedFile and SyncDoneFile): go,
//     complete, and abort, nothing written, start what the record holds
//     again and wait until it is healthy; partial, written in part,
//     leaves it down and marks the environment (remote.SyncIncompleteFile),
//     as abort does on one marked already; then finish child with the word;
//   - settle: a sync's files no holder decided on (it was killed): the
//     environment marked, finish child partial. Labels it cannot read
//     only warn: every activation runs it;
//   - import <service> [last]: the stream's spool into the service (the
//     capability's import), the spool removed whatever happens; with
//     last, the copy's last write, remote.SyncDoneFile once it went;
//   - end-import <service>: what an import of it killed outright left, ended
//     by its script, which lives on (importOnTarget);
//   - list: name, label (<method>+<stop word>), state and entries of mnt,
//     one service per line, then the service of an import's mark
//     (listMark);
//   - start-left: the record's one step after a run step (startLeft);
//   - still-down: what of the record's lines is not up, starting nothing
//     (recordDownNow).
func runSyncServices(cwd string, args []string) int {
	switch {
	case len(args) == 1 && (args[0] == "prepare" || args[0] == "list" || args[0] == "settle" || args[0] == "wipe"):
	case len(args) == 2 && args[0] == "prepare" && args[1] == "first":
	case len(args) == 2 && args[0] == "finish" && slices.Contains([]string{"go", "abort", "partial"}, args[1]):
	case len(args) == 2 && args[0] == "import":
	case len(args) == 3 && args[0] == "import" && args[2] == "last":
	case len(args) == 2 && args[0] == "end-import":
	case len(args) == 1 && args[0] == "start-left":
		return startLeft(cwd)
	case len(args) == 1 && args[0] == "still-down":
		return recordDownNow(cwd)
	default:
		// Each step's words, after it.
		steps := map[string][]string{"prepare": {"[first]"}, "finish": {"go|abort|partial"}, "settle": nil, "import": {"<service>", "[last]"}, "end-import": {"<service>"}, "list": nil, "wipe": nil, "start-left": nil, "still-down": nil}
		u := cli.UsageError{Flag: cli.SyncServicesFlag, Needs: "a step"}
		if len(args) > 0 {
			u.Word = args[0]
			if words, ok := steps[args[0]]; ok {
				u = cli.WordsError(cli.SyncServicesFlag, args, append(args[:1:1], words...)...)
			}
		}
		u.Usage = cli.SyncServicesFlag + " prepare [first] | finish go|abort|partial | settle | import <service> [last] | end-import <service> | list | wipe | start-left | still-down"
		return usage(nil, u)
	}
	projectDir, services, err := cli.SyncServices(cwd, os.Environ())
	recordAlone := false
	if err != nil {
		if args[0] == "finish" && args[1] == "go" {
			// Complete, but neither checked nor owned as its labels say (childFinish): nothing
			// runs on it, as when its owners could not be given back, until a sync completes.
			code := failErr(err)
			if merr := markIncomplete(filepath.Dir(cwd), "", remote.IncompleteFinish, "the copy completed, but its labels did not read: "+err.Error(), invocationOp(), false); merr != nil {
				failErr(merr)
			}
			return code
		}
		// A settle, and a finish that restores (abort, partial), go on with what the record says
		// is down: whatever does not start again is named to the holder (childFinish).
		verb, ok := map[string]string{"settle": "settling", "finish": "finishing"}[args[0]]
		if !ok {
			return failErr(err)
		}
		report.SayAll(report.WarnLevel, "", fmt.Errorf("%s with the record alone: %w", verb, err))
		if projectDir, err = cli.FindProjectDir(cwd); err != nil {
			return failErr(err)
		}
		services = nil
		recordAlone = true
	}
	base := filepath.Dir(cwd)
	p := place{cwd: cwd, projectDir: projectDir, base: base, recordAlone: recordAlone}
	set := cli.DataStops(services, cli.SyncChild, "")
	// The hooks' DEVOPSY_DATA_STOP: the labels' set, but what the record
	// says is down at finish child partial and settle (recordHookEnv).
	env := dataHookEnv(services, cli.StoppedNames(set))
	switch args[0] {
	case "list":
		return childList(p, services)
	case "import":
		return syncImport(p, args[1], len(args) == 3, services, set, env)
	case "wipe":
		signal.Ignore(syscall.SIGPIPE, syscall.SIGHUP)
		if err := wipeData(p); err != nil {
			return failErr(err)
		}
		return 0
	case "end-import":
		signal.Ignore(syscall.SIGPIPE, syscall.SIGHUP, syscall.SIGINT)
		if _, _, err := importOnTarget(cwd, base, args[1], services); err != nil {
			return failErr(err)
		}
		return 0
	}
	// A session gone is no reason to die halfway: the holder restores
	// what this stopped.
	signal.Ignore(syscall.SIGPIPE, syscall.SIGHUP)
	switch args[0] {
	case "settle":
		return childSettle(p, services)
	case "prepare":
		return childPrepare(p, services, set, env, len(args) == 2)
	}
	return childFinish(p, services, set, env, args[1])
}

// place is where a sync's child-side word runs: its directory in the
// release (cwd), its project and the environment's directory, which stay
// the same for the whole command.
type place struct {
	cwd, projectDir, base string
	// recordAlone is a place whose labels did not read: what is down is what the record says.
	recordAlone bool
}

// recordHookEnv is the hooks' environment with what the record says is down.
func recordHookEnv(cwd string, services []cli.SyncService) []string {
	rec, _ := readSyncRecord(cwd)
	return dataHookEnv(services, rec.stops)
}

// childList prints the child's services for the parent's push, and its mark.
func childList(p place, services []cli.SyncService) int {
	states, err := serviceStates(p.cwd)
	if err != nil {
		return failErr(err)
	}
	// Two owners on one entry would leave the parent to pick one.
	if _, err := cli.MntOwners(services); err != nil {
		return failErr(err)
	}
	m, err := ownMap(p.cwd)
	if err != nil {
		return failErr(fmt.Errorf("the child's own uids: %w", err))
	}
	mnt, _ := filepath.EvalSymlinks(filepath.Join(p.projectDir, "mnt"))
	fmt.Printf("%s\t%d\t%d\n", listUIDs, m.Env, m.Project)
	for _, s := range services {
		reflink := ""
		if s.Reflink {
			reflink = listReflink
		}
		kinds := ""
		if mnt != "" {
			kinds = listKinds(mnt, s)
		}
		fmt.Printf("%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", s.Name, syncListLabel(s), cmp.Or(states[s.Name], "none"), strings.Join(s.Dirs, " "), listOwners(s), strings.Join(cli.VolumeKeys(s.Volumes), " "), reflink, kinds)
	}
	if m := readMark(p.base); m.IsImport() {
		fmt.Printf("%s\t%s\n", listMark, m.From)
	} else if m.IsRestore() {
		// The services the snapshot holds data of, each line one: all
		// of it a sync must copy to clear the mark.
		mf, err := readManifest(filepath.Join(snapshotPathsOf(p.cwd).snaps, m.From))
		if err != nil {
			return failErr(fmt.Errorf("the snapshot a restore's mark names (%s): %w", m.From, err))
		}
		for _, ms := range mf.services {
			fmt.Printf("%s\t%s\t%s\t%s\n", listRestore, ms.name, strings.Join(ms.entries, " "), strings.Join(ms.volumes, " "))
		}
	}
	return 0
}

// childSettle marks an environment whose sync's files no holder decided
// on: its data may be anything from untouched to complete, never
// finished by finish child go.
func childSettle(p place, services []cli.SyncService) int {
	// What a take killed outright left stopped starts again first,
	// unless the environment is marked.
	if err := settleStops(p.cwd, p.base); err != nil {
		return failErr(err)
	}
	// A gate left is a dead holder's (settle runs under the lock, before a
	// holder opens its own): gone, nothing claims it, and its sync's key
	// does nothing any more (--sync-child).
	gates, _ := filepath.Glob(filepath.Join(p.base, remote.SyncOpenPrefix+"*"))
	for _, g := range gates {
		_ = os.Remove(g)
	}
	started, taken := filepath.Join(p.base, remote.SyncStartedFile), filepath.Join(p.base, remote.SyncTakenFile)
	if !fileExists(started) && !fileExists(taken) {
		return 0
	}
	report.Info("an earlier sync into " + p.base + " left its files (its holder was killed before it was done): its data counts as a partial copy")
	code := 0
	// Taken first, as a holder deciding would: nothing appends any
	// more, and what its record names is ended before anything else.
	if fileExists(started) {
		_ = os.Rename(started, taken)
	}
	// The mark is that sync's, by the id its files' first line names.
	op := filesSync(taken)
	if err := endWriters(p.cwd, p.base, services); err != nil {
		code = failErr(err)
	}
	// A holder killed after marking it said why already; an import's
	// mark is replaced: the data is partly a sync's now.
	if err := markIncomplete(p.base, "", remote.IncompleteSettled, "a sync's holder ended before it decided: the data may be anything from untouched to complete", op, true); err != nil {
		code = failErr(err)
	}
	_ = os.Remove(taken)
	syncLeftovers(p.base)
	if err := runDataHook(context.Background(), p.cwd, p.projectDir, recordHookEnv(p.cwd, services), nil, nil, nil, "finish", "child", "partial"); err != nil {
		code = failErr(fmt.Errorf("the data capability's finish child partial: %w", err))
	}
	return code
}

// childPrepare readies the child for a copy, settling first; first says the
// release has nothing current. Whatever fails, finish abort restores only
// what it stopped.
func childPrepare(p place, services []cli.SyncService, set []cli.Stopped, env []string, first bool) int {
	if code := childSettle(p, services); code != 0 {
		return code
	}
	// The child refuses before anything stops anywhere: its holder
	// runs this before the parent's push starts.
	// The record first: whatever fails from here, finish abort then
	// restores only what this sync stopped. A child without any
	// container is on its first release, said in the record now:
	// imports create containers before finish looks.
	states, err := serviceStates(p.cwd)
	if err != nil {
		return failErr(err)
	}
	// A release with nothing current says so: a first one that
	// failed may have left containers (an import's).
	if err := startSyncState(p.cwd, len(states) == 0 || first); err != nil {
		return failErr(err)
	}
	// An import a killed devopsy left may still load: ended, and what
	// it stops recorded, before anything streams into it; a restore's
	// extracting containers likewise.
	if err := endMarkedWriters(p.cwd, p.base, services); err != nil {
		return failErr(err)
	}
	if streams, _ := cli.SyncCustomServices(services); len(streams) > 0 && !isExecutable(dataHookFile(p.projectDir, "import")) {
		return fail(fmt.Sprintf("%s labeled %s=%s: the child's release needs an executable .devopsy/capabilities/%s/import", strings.Join(streams, ", "), cli.DataCopyLabel, cli.CopyCustom, cli.DataCapability))
	}
	if err := runDataHook(context.Background(), p.cwd, p.projectDir, env, nil, nil, nil, "prepare", "child"); err != nil {
		return failErr(fmt.Errorf("the data capability's prepare child: %w", err))
	}
	// What depends on the child's data services and runs on during
	// the copy, unlabeled: named (the parent's labels say what is
	// copied, unknown here).
	var data []string
	for _, s := range services {
		if s.Copies() {
			data = append(data, s.Name)
		}
	}
	dependentNotices(p.cwd, services, data, set)
	// A link in the child's data making a bind source lead out of its
	// entry would have finish go refuse the copy, the parent stopped
	// for nothing: refused before anything stops (review), but under
	// --reset, whose wipe removes it. Which entries the copy replaces
	// is the parent's to say: one there is refused too, said.
	if os.Getenv(remote.SyncResetEnv) == "" {
		if err := cli.CheckLeavingBinds(services, nil, "the sync: nothing stopped, nothing copied", report.Offer(report.Fix, "start it over from its parent (all its data goes, its shared/.env stays):", remote.Session{Address: childHint()}.On("--reset"))); err != nil {
			return failErr(err)
		}
	}
	// The volumes a copy writes into, made when missing (a first
	// release, a volume added since) as compose would: the parent's
	// rsync never makes one.
	if err := ensureVolumes(context.Background(), p.cwd, composeName(p.cwd), copiedVolumes(services), services); err != nil {
		return failErr(err)
	}
	if _, err := stopServices(p.cwd, set); err != nil {
		return failErr(err)
	}
	return 0
}

// childFinish ends the child's side of a sync on the holder's word (go, abort
// or partial).
func childFinish(p place, services []cli.SyncService, set []cli.Stopped, env []string, word string) int {
	code := 0
	incomplete := filepath.Join(p.base, remote.SyncIncompleteFile)
	if word == "abort" && fileExists(incomplete) {
		// Nothing written this time, but the data is an earlier sync's
		// partial copy still, or an import's.
		word = "partial"
	}
	hookEnv := env
	var leftStops []string
	var startErr error
	if word == "go" {
		// The copy may have brought a symbolic link that makes a bind
		// source lead out of its entry (the parent's data, a restored
		// snapshot's there): Docker would mount that of the host at the
		// services' start, so nothing starts, the copy kept as one whose
		// finish refused it (review: the data outlives the checks of
		// the release it was checked in).
		if _, now, err := cli.SyncServices(p.cwd, os.Environ()); err == nil {
			if lerr := cli.CheckLeavingBinds(now, nil, "the copy: nothing started"); lerr != nil {
				var bad []string
				for _, s := range now {
					bad = append(bad, s.LeavingBinds...)
				}
				code = fail("the copy brings a symbolic link out of its entry where a service bind-mounts: " + strings.Join(bad, ", ") + ": nothing started")
				why := "the copy completed, but brought a symbolic link out of its entry where a service bind-mounts (" + strings.Join(bad, ", ") + "), which Docker would mount from the host: nothing runs on the data until a sync without it completes"
				if err := markIncomplete(p.base, "", remote.IncompleteFinish, why, invocationOp(), false); err != nil {
					failErr(err)
				}
				word, hookEnv = "partial", recordHookEnv(p.cwd, services)
			}
		}
	}
	switch word {
	case "go":
		// The copy carried the parent's owners, its volumes' roots included: theirs back,
		// before anything starts on them (a reset's too, after its copy). When that fails the
		// data stays marked and its services down, as a copy that did not complete leaves them.
		if err := ownProjectVolumes(context.Background(), p.cwd, newContainer("sync", composeName(p.cwd), "finish-owners", remote.SyncTask("finish"))); err != nil {
			code = failErr(err)
			if merr := markIncomplete(p.base, "", remote.IncompleteFinish, "the copy completed, but its volumes' roots could not be given to their owners: "+err.Error(), invocationOp(), false); merr != nil {
				failErr(merr)
			}
			break
		}
		// Complete: whatever an earlier sync or import left is replaced.
		_ = clearMark(p.base, func(*remote.Incomplete) bool { return true })
		var written []string
		for _, s := range services {
			if s.Copy == cli.CopyVolumes {
				written = append(written, s.Name)
			}
		}
		if err := restoreServices(p.cwd, services, restoreOpts{create: true, recreate: true, fallback: cli.StoppedNames(set), written: written}); err != nil {
			// The data is complete and unmarked: what the record still names stays down (its
			// stops, and what it could not make), named to the holder (leftDown). Said once the
			// hook decided: a warning where it accepts the copy, the sync going on to its run
			// step, whose end says the one error for what still stays down.
			startErr = err
			leftStops = recordDown(p.cwd)
		}
	case "abort":
		if rec, _ := readSyncRecord(p.cwd); p.recordAlone || !rec.ofSync() {
			// A prepare that returned before its settle (its labels unread, a settle that
			// failed, no record at all), or labels unread now: only what this sync stopped
			// itself starts again, the rest of the record left to whatever settles next; the
			// hook told what it starts.
			own, down, err := restoreOwnStops(p.cwd)
			hookEnv = dataHookEnv(services, own)
			if err != nil {
				code = failErr(err)
				leftStops = down
			}
			break
		}
		// Its prepare settled: the whole record is this sync's to restore. A first release's
		// services are not created on empty data: it does not go live.
		if err := restoreServices(p.cwd, services, restoreOpts{}); err != nil {
			code = failErr(err)
			leftStops = recordDown(p.cwd)
		}
	case "partial":
		// Whatever may still write into the data ends first.
		if err := endWriters(p.cwd, p.base, services); err != nil {
			code = failErr(err)
		}
		// The holder marked it already, saying why, when the copy wrote;
		// when it wrote nothing the mark stays as it was, an import's too,
		// and what this sync stopped comes back: only what was down
		// before stays down.
		if readMark(p.base) == nil {
			if err := markIncomplete(p.base, "", remote.IncompleteCopy, "the copy did not complete", invocationOp(), false); err != nil {
				code = failErr(err)
			}
		}
		if !fileExists(filepath.Join(p.base, remote.SyncTakenFile)) {
			if _, down, err := restoreOwnStops(p.cwd); err != nil {
				code = failErr(err)
				// What it stopped itself and could not start again; the rest stays down by
				// design, under the mark.
				leftStops = down
			}
		}
		// A reset cut in its wipe took every container: nothing stays down that it stopped.
		if rec, _ := readSyncRecord(p.cwd); len(rec.stops) > 0 && !fileExists(filepath.Join(p.base, remote.SyncWipingFile)) {
			verb := " stays down"
			if len(rec.stops) > 1 {
				verb = " stay down"
			}
			report.Info(report.JoinAnd(rec.stops) + verb + ": the data is partial until a sync completes")
			restartAlwaysNotice(services, rec.stops)
		}
		hookEnv = recordHookEnv(p.cwd, services)
	}
	// Whatever the word: this sync's imports took their spools, and its facts in the record end.
	syncLeftovers(p.base)
	if err := endSyncFacts(p.cwd); err != nil {
		code = failErr(err)
	}
	accepted := false
	if err := runDataHook(context.Background(), p.cwd, p.projectDir, hookEnv, nil, nil, nil, "finish", "child", word); err != nil {
		code = failErr(fmt.Errorf("the data capability's finish child %s: %w", word, err))
		// A sync completes with its finish: until one does, nothing runs
		// on what it left (the hook says what stays up).
		if word == "go" {
			why := "the copy completed, but the project's data capability refused it: finish child go failed (" + err.Error() + "); a sync completes only once its finish accepts the copy, and nothing runs on the data until one does"
			if err := markIncomplete(p.base, "", remote.IncompleteFinish, why, invocationOp(), false); err != nil {
				failErr(err)
			}
		}
	} else if word == "go" {
		// What --status says is the last sync (remote.SyncedFile).
		where := "other"
		if os.Getenv(remote.SyncSameServerEnv) != "" {
			where = "same"
		}
		line := time.Now().UTC().Format("2006-01-02 15:04:05") + "\t" + os.Getenv(remote.SyncFromTargetEnv) + "\t" + where + "\t" + os.Getenv(remote.SyncIDEnv) + "\n"
		if err := os.WriteFile(filepath.Join(p.base, remote.SyncedFile), []byte(line), 0o644); err != nil {
			report.SayErr(report.WarnLevel, fmt.Errorf("could not record the sync for --status: %w", err))
		}
		accepted = true
	}
	// Its services not all started again: their names for the holder's activity
	// (remote.LeftDownFile), whatever the word.
	var down []string
	if errors.Is(leftDown(p.base, leftStops), errLeftDown) {
		down = slices.Sorted(slices.Values(leftStops))
	}
	return finishExit(code, accepted, down, startErr)
}

// finishExit is a finish's exit, code what failed before its start's error startErr was said:
// remote.LeftDownExit only once synced (accepted), services left down (down, named to the
// holder) and nothing else failed, its start's failure then a warning naming them and saying
// the run step goes on; else the start's failure an error, code kept where it is one (the
// hook's, the record's).
func finishExit(code int, accepted bool, down []string, startErr error) int {
	if len(down) > 0 && accepted && startErr != nil && code == 0 {
		report.SayErr(report.WarnLevel, &report.Failure{Msg: report.Names(down).String() + " did not start again", Details: []string{"the run step runs anyway, and once it goes through, devopsy starts what is still down"}, Err: startErr})
		return remote.LeftDownExit
	}
	if startErr != nil {
		if c := failErr(startErr); code == 0 {
			code = c
		}
	}
	return code
}

// recordDown is what the sync's record at cwd still names (after a restore that failed, for
// start-left, still-down): its stops, and what a finish could not make.
func recordDown(cwd string) []string {
	rec, _ := readSyncRecord(cwd)
	down := slices.Clone(rec.stops)
	for _, n := range rec.make {
		if !slices.Contains(down, n) {
			down = append(down, n)
		}
	}
	return down
}

func fileExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// wipeChild runs the child's --sync-services wipe on this server
// (--sync-exec), right after a reset's first claim.
func wipeChild(ctx context.Context) error {
	self, err := os.Executable()
	if err != nil {
		self = "devopsy"
	}
	cmd := exec.CommandContext(ctx, self, cli.SyncExecFlag, cli.SyncServicesFlag, "wipe")
	stderr := childErr()
	defer stderr.Flush()
	cmd.Stdout, cmd.Stderr, cmd.Env = childOut(), stderr, syncExecEnv(os.Environ())
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("wiping the child: %w: it holds a partial copy now", err)
	}
	return nil
}

// syncImport is --sync-services import <name>: the spool the parent's
// export wrote (complete: the push only calls this after the export
// exited 0) into the child's service, through the data capability's
// import. The service is brought up unless the child's side stops it
// (set). The spool goes whatever happens, an interrupt included.
func syncImport(p place, name string, last bool, services []cli.SyncService, set []cli.Stopped, env []string) (code int) {
	spool := remote.StreamSpool(p.base, name, os.Getenv(remote.SyncIDEnv))
	defer os.Remove(spool)
	ctx, stop := interruptible()
	defer stop()
	if os.Getenv(remote.SyncWatchEnv) != "" {
		ctx = watchSession(ctx)
	}
	s, ok := cli.SyncFind(services, name)
	if !ok || s.Copy != cli.CopyCustom {
		return fail(fmt.Sprintf("the child's %s is not labeled %s=%s: the parent's export of it has nowhere to go", name, cli.DataCopyLabel, cli.CopyCustom))
	}
	f, err := os.Open(spool)
	if err != nil {
		return failErr(fmt.Errorf("the spool for %s: %w", name, err))
	}
	defer f.Close()
	// A reset's first write wipes the child before anything is brought up
	// for this import.
	if os.Getenv(remote.SyncResetEnv) != "" {
		first, err := claimWrite(p.base)
		if err != nil {
			return failErr(err)
		}
		if first {
			// Recorded first, so a holder deciding meanwhile ends this
			// devopsy, which wipes.
			if err := recordWrite(p.base, remote.WriterLine(name, os.Getpid(), "none")); err != nil {
				return failErr(err)
			}
			if err := wipeData(p); err != nil {
				return failErr(err)
			}
		}
	}
	// What the service was before the sync brought it up: running, it is
	// recorded as the sync's to start again if a cut ends this import.
	was := ""
	if !slices.Contains(cli.StoppedNames(set), name) {
		// A first release (the record says so) keeps it up, for the
		// finish hook and the run step, unless it is in a profile that is
		// not up; otherwise one down before the sync goes down again.
		// A first release creates what the service needs, but what the
		// sync stopped (a retried one finds containers) stays down.
		rec, _ := readSyncRecord(p.cwd)
		down, state, err := upFor(ctx, p.cwd, name, rec.first && s.Active(composeProfiles(p.cwd)), !rec.first || len(rec.stops) > 0)
		if err != nil {
			code := failErr(err)
			if err := down(); err != nil {
				failErr(err)
			}
			return code
		}
		was = state
		defer func() {
			if err := down(); err != nil {
				code = failErr(err)
			}
		}()
	}
	// The service's data changes from here: claimed, and recorded, so a
	// holder that decides while this runs ends it (endWriters).
	if _, err := claimWrite(p.base); err != nil {
		return failErr(err)
	}
	if err := recordWrite(p.base, remote.WriterLine(name, os.Getpid(), was)); err != nil {
		return failErr(err)
	}
	if err := runDataHook(ctx, p.cwd, p.projectDir, env, f, nil, nil, "import", name); err != nil {
		code = failErr(fmt.Errorf("the data capability's import %s: %w", name, err))
	} else if last {
		if err := recordWrite(p.base, remote.DoneLine(os.Getenv(remote.SyncIDEnv))); err != nil {
			code = failErr(err)
		}
	}
	return code
}

// wipeData takes the child at cwd (base its directory) down for a
// reset, right after the reset's first claim: what an import a killed
// devopsy left may still extract, every container of every profile and
// the named volumes, an older release's too, every entry of mnt emptied as root, every data
// service's history started over (images.Set.ResetLanding, its holds
// derived again); its shared/.env and
// its release, images included, stay. The record then says first
// release, nothing stopped: finish go creates the services with data
// and the child side's set, and the run step the rest.
func wipeData(p place) error {
	// The address as typed, the session's on this release, else the sync's.
	who := p.base
	if to := childTyped(); to != "" {
		who = "@" + to
	}
	report.Info("resetting " + who + ": every container and volume goes and mnt is emptied; its shared/.env stays")
	// From here to its end a cut leaves what only a reset completes, the file naming the reset
	// (its sync's id) for the activity's sweep.
	id := os.Getenv(remote.SyncIDEnv)
	wiping := filepath.Join(p.base, remote.SyncWipingFile)
	if err := os.WriteFile(wiping, []byte(id+"\n"), 0o600); err != nil {
		return err
	}
	if err := removeLeft(composeName(p.cwd), remote.TaskImport); err != nil {
		return err
	}
	if err := composeDownProject(context.Background(), p.cwd, errOut, true, "--volumes", "--remove-orphans"); err != nil {
		return fmt.Errorf("docker compose down: %w", err)
	}
	// The sync's task, so a holder deciding meanwhile removes it
	// (endWriters): no write outlives its sync.
	wipe := newContainer("sync", composeName(p.cwd), id+"-wipe", remote.SyncTask(id))
	if err := emptyMnt(context.Background(), p.projectDir, wipe); err != nil {
		return err
	}
	// The data is gone: every data service's history starts over, the
	// ones the copy writes nothing for included (the holder's sync-done
	// takes the copied ones over once the copy is complete). Under the
	// holder's release lock.
	set, err := copyImages(p.cwd)
	if err != nil {
		return err
	}
	if err := land(set, p.base, remote.ReleaseFile(p.projectDir, ""), set.ResetLanding()); err != nil {
		return fmt.Errorf("the data is wiped, but %w", err)
	}
	// Its owned entries back, as a release left them: finish go creates
	// the services with data, and a stream's import brings its service
	// up, on entries Docker would otherwise make root's. Its volumes
	// too, for the rsync to write into.
	owned, err := projectOwners(p.cwd)
	c := newContainer("sync", composeName(p.cwd), id+"-owners", remote.SyncTask(id))
	if err == nil {
		err = ownMnt(context.Background(), owned.mnt, owned.entries, c)
	}
	if err == nil {
		err = ensureVolumes(context.Background(), p.cwd, composeName(p.cwd), copiedVolumes(owned.services), owned.services)
	}
	if err == nil {
		err = ownVolumes(context.Background(), p.cwd, composeName(p.cwd), owned.volumes, owned.services, c)
	}
	if err != nil {
		return err
	}
	rec, _ := readSyncRecord(p.cwd)
	rec.first, rec.stops, rec.own, rec.snaps, rec.make = true, nil, nil, nil, nil
	if err := rec.write(p.cwd); err != nil {
		return err
	}
	return os.Remove(wiping)
}

// syncLeftovers removes what earlier syncs left in base, as a finish or
// a settle of a killed holder does (both under the release lock): every
// stream's spool, dump-sized (another sync's push starts only once its
// holder holds the lock, so none is being written), and the pending
// inherited variables older than any wait for the lock (one may be
// fresh: written before its holder waits).
func syncLeftovers(base string) {
	spools, _ := filepath.Glob(filepath.Join(base, remote.StreamSpoolPrefix+"*"))
	for _, f := range spools {
		_ = os.Remove(f)
	}
	pendings, _ := filepath.Glob(filepath.Join(base, remote.SyncInheritPrefix+"*"))
	for _, f := range pendings {
		if fi, err := os.Stat(f); err == nil && time.Since(fi.ModTime()) > staleInherit {
			_ = os.Remove(f)
		}
	}
}
