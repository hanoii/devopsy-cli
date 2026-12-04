package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// The data capability's hooks and a custom copy's streams, which syncs, exports and imports
// run.

// dataHookFile is the data capability's action in the project at
// projectDir (its .devopsy/).
func dataHookFile(projectDir, action string) string {
	return filepath.Join(projectDir, "capabilities", cli.DataCapability, action)
}

// dataHookEnv are the variables every data capability action gets about
// its own side: the services by how a copy carries them, and stop, what the operation
// stops there (cli.DataLists).
func dataHookEnv(services []cli.SyncService, stop []string) []string {
	volumes, custom, stops := cli.DataLists(services, stop)
	return []string{remote.DataVolumesEnv + "=" + volumes, remote.DataCustomEnv + "=" + custom, remote.DataStopEnv + "=" + stops}
}

// runDataHook runs the data capability's action (args[0]) with args, in
// the project at cwd, with env over this process's: only when its file is
// there, except export and import, which a custom service needs (their
// callers check first). stdin nil is empty, stdout nil is errOut;
// started, when not nil, gets its pid (its process group's) before the
// hook runs, and the hook runs only once it returned nil
// (hookStartEnv): an import records its writer there, so no hook loads
// unrecorded, whatever happens to this devopsy meanwhile. Its own
// process group, all of it ended when ctx is (a pipeline's commands too,
// a dump and what compresses it).
func runDataHook(ctx context.Context, cwd, projectDir string, env []string, stdin io.Reader, stdout io.Writer, started func(pid int) error, args ...string) error {
	if a := args[0]; a != "export" && a != "import" && !isExecutable(dataHookFile(projectDir, a)) {
		return nil
	}
	self, err := os.Executable()
	if err != nil {
		self = "devopsy"
	}
	report.Info("running 'devopsy --capability " + cli.DataCapability + " " + strings.Join(args, " ") + "'")
	cmd := exec.CommandContext(ctx, self, append([]string{"--capability", cli.DataCapability}, args...)...)
	cmd.Dir = cwd
	// The session's watching is devopsy's, never the hook's: a hook
	// running devopsy --export would take its own /dev/null stdin for a
	// session gone.
	// Its operation holds what the record says it stopped: a devopsy the
	// hook runs leaves those down (settleStops).
	cmd.Env = proofEnv(append(append(slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, remote.SyncWatchEnv+"=") || strings.HasPrefix(kv, remote.HeartbeatEnv+"=")
	}), env...), remote.HeldStopsEnv+"=1"))
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	if stdout == nil {
		cmd.Stdout = errOut
	}
	cmd.Stderr = errOut
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// A cut starts the group's one grace (hookGrace), its leader killed at its end
	// (WaitDelay), what is left of the group after it (below): never a second grace.
	group := ending{group: true, grace: hookGrace}
	var cut atomic.Int64
	cmd.Cancel = func() error {
		cut.Store(time.Now().UnixNano())
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	}
	cmd.WaitDelay = hookGrace
	var gate, gated *os.File
	if started != nil {
		if gated, gate, err = os.Pipe(); err != nil {
			return err
		}
		defer gate.Close()
		cmd.ExtraFiles = []*os.File{gated}
		cmd.Env = append(cmd.Env, hookStartEnv+"=1")
	}
	err = cmd.Start()
	if gated != nil {
		gated.Close()
	}
	if err == nil {
		if started != nil {
			// No byte, the hook's devopsy runs nothing: a failed
			// record, or this devopsy gone before writing it.
			if err = started(cmd.Process.Pid); err == nil {
				_, err = gate.Write([]byte{0})
			}
			gate.Close()
		}
		if werr := cmd.Wait(); err == nil {
			err = werr
		}
	}
	// What the hook left running in its group (a child it put in the
	// background) ends with it, killed once hookGrace passed since its
	// first SIGTERM (a cut's, else this one): hooks run in the
	// foreground, and nothing of one may write into a child past its
	// sync. What it started outside its group (setsid, docker exec -d) is
	// its own.
	if cmd.Process != nil && groupAlive(cmd.Process.Pid) {
		report.Warn("the data capability's " + strings.Join(args, " ") + " left processes running: ending them (hooks run in the foreground)")
		if at := cut.Load(); at != 0 {
			group.grace -= time.Since(time.Unix(0, at))
			group.rest([]int{cmd.Process.Pid})
		} else {
			group.end([]int{cmd.Process.Pid})
		}
		if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success() {
			err = nil
		}
	}
	return interrupted(ctx, err)
}

// hookStartEnv tells the devopsy runDataHook starts that its hook runs
// only once a byte comes on fd 3, which runDataHook sends after started:
// awaitHookStart, before anything else.
const hookStartEnv = "DEVOPSY_INTERNAL_HOOK_START"

// awaitHookStart reads the byte hookStartEnv announces and reports
// whether it came; the variable goes, so nothing the hook runs sees it.
func awaitHookStart() bool {
	os.Unsetenv(hookStartEnv)
	f := os.NewFile(3, "hook start")
	defer f.Close()
	var b [1]byte
	n, _ := f.Read(b[:])
	return n == 1
}

// exportStream is the first half of a custom service's copy: the
// parent's export writes its data into a spool file in the child's
// directory (on the same server directly, across servers through an SSH
// session to the child), and only once every export exited 0 does the
// child's --sync-services import read it (importStream), the parent's
// services started again meanwhile: the import never reads the parent.
// A cut export never reaches the import; its partial spool is removed
// here on the same server, by the child's finish across servers.
func exportStream(ctx context.Context, cwd, projectDir, name string, env []string) error {
	spool := remote.StreamSpool(os.Getenv(remote.SyncToBaseEnv), name, os.Getenv(remote.SyncIDEnv))
	to := os.Getenv(remote.SyncToEnv)
	report.Info("exporting " + name)
	var err error
	if to == "" {
		var f *os.File
		if f, err = os.OpenFile(spool, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600); err != nil {
			return fmt.Errorf("the spool for %s: %w", name, err)
		}
		err = runDataHook(ctx, cwd, projectDir, env, nil, f, nil, "export", name)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			_ = os.Remove(spool)
		}
	} else {
		err = exportInto(ctx, cwd, projectDir, name, env, to)
	}
	if err != nil {
		return fmt.Errorf("export %s: %w: nothing imported", name, err)
	}
	if ctx.Err() != nil {
		return interrupted(ctx, nil)
	}
	return nil
}

// importStream runs the child's --sync-services import of name, from
// the spool its export filled (exportStream), last for the copy's last
// write.
func importStream(ctx context.Context, name string, last bool) error {
	self, err := os.Executable()
	if err != nil {
		self = "devopsy"
	}
	importArgs := []string{cli.SyncExecFlag, cli.SyncServicesFlag, "import", name}
	if last {
		importArgs = append(importArgs, "last")
	}
	trace(append([]string{"devopsy"}, importArgs...))
	cmd := exec.CommandContext(ctx, self, importArgs...)
	stderr := childErr()
	defer stderr.Flush()
	cmd.Stdout, cmd.Stderr = childOut(), stderr
	// The import watches its stdin (SyncWatchEnv, passed on by
	// --sync-exec): a pipe kept open until the import ends or the sync is
	// cancelled, so an import on another server stops as soon as this
	// side is gone, as the push does, instead of writing on while the
	// holder restores. On this server it gets SIGTERM too. Either way it
	// ends its own and removes the spool.
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	var closeOnce sync.Once
	closeW := func() { closeOnce.Do(func() { w.Close() }) }
	defer closeW()
	stopWatch := context.AfterFunc(ctx, closeW)
	defer stopWatch()
	defer heartbeat(w)()
	cmd.Stdin = r
	cmd.Env = syncExecEnv(append(os.Environ(), remote.SyncWatchEnv+"=1"))
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = importGrace
	err = cmd.Start()
	r.Close()
	if err == nil {
		err = cmd.Wait()
	}
	if err != nil {
		if ctx.Err() != nil {
			return interrupted(ctx, err)
		}
		return fmt.Errorf("import %s: %w", name, err)
	}
	return nil
}

// childSSHArgs are ssh's arguments for a session from the parent's
// server to the child's (to) asking req of it, with the sync's key, whose
// forced command takes the request (--sync-child): -o option,
// remote.ChildSSH, -T, extra, the sync's port; traced.
func childSSHArgs(to string, req syncRequest, option string, extra ...string) []string {
	args := append([]string{"-o", option}, remote.ChildSSH()...)
	args = append(append(args, "-T"), extra...)
	if p := os.Getenv(remote.SyncSSHPortEnv); p != "" {
		args = append(args, "-p", p)
	}
	if b, err := strconv.Atoi(os.Getenv(remote.HeartbeatEnv)); err == nil {
		req.Beat = b
	}
	req.Command = remote.Command
	data, _ := json.Marshal(req)
	trace(append([]string{"ssh"}, append(args, to, string(data))...))
	return append(args, to, string(data))
}

// exportInto runs the export of name with its stdout written to its spool
// on the child's server (to), which the child names (a spool request).
// Both must succeed.
func exportInto(ctx context.Context, cwd, projectDir, name string, env []string, to string) error {
	sshArgs := childSSHArgs(to, syncRequest{Spool: name}, "ClearAllForwardings=yes")
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	cat := remote.SSHCommandContext(ctx, sshArgs...)
	stderr := childErr()
	defer stderr.Flush()
	cat.Stdin, cat.Stdout, cat.Stderr = r, childOut(), stderr
	if err := cat.Start(); err != nil {
		r.Close()
		w.Close()
		return err
	}
	r.Close()
	exported := runDataHook(ctx, cwd, projectDir, env, nil, w, nil, "export", name)
	w.Close()
	written := cat.Wait()
	// A session that failed first makes the export fail too (a broken
	// pipe): its own error says why.
	if written != nil && ctx.Err() == nil {
		return fmt.Errorf("writing it into %s: %w", to, written)
	}
	return exported
}
