package main

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// The session's proof as the server's devopsy holds it (internals/sessions.md, "The proof"): taken
// out of its environment first thing, given to the one writer on the session's stderr (errOut),
// and handed on only to a devopsy it starts whose stderr it passes on as it came (proofEnv) or to a
// project's file as a descriptor (proofFile).

// sessionProof is the token of the session this devopsy runs in on a server, "" for none: its
// own lines go framed with it (errOut), so the operator tells them from a step's.
var sessionProof string

// sayProof is sessionProof when it came in the environment, which only a script of devopsy's own
// sets: --say proves with it alone, so from a project's command its words go out as the caller's.
var sayProof string

// takeProof takes the session's token out of the environment (report.ProofEnv), else out of the
// descriptor a project's file inherited (report.ProofFDEnv), a token only as 32 hex digits, for
// errOut and --say: nothing this devopsy runs or execs gets either, the descriptor closed on exec.
func takeProof() {
	token, set := os.LookupEnv(report.ProofEnv)
	fd, hasFD := os.LookupEnv(report.ProofFDEnv)
	os.Unsetenv(report.ProofEnv)
	os.Unsetenv(report.ProofFDEnv)
	if hasFD {
		fdToken := proofFromFD(fd)
		if !set {
			token = fdToken
		}
	}
	if !report.ValidToken(token) {
		return
	}
	proveWith(token)
	if set {
		sayProof = token
	}
}

// proveWith makes token the session's: this devopsy's lines are proven with it (errOut), and
// what it hands on gets it (proofEnv, proofFile).
func proveWith(token string) {
	sessionProof = token
	errOut.mu.Lock()
	errOut.proof = token
	errOut.mu.Unlock()
}

// proofFromFD is the token in the file open at the descriptor fd names, read where it starts
// (pread: the descriptor is the project file's, shared with every devopsy it calls), the
// descriptor then closed on exec, "" for none. A number of no such file reads nothing: the
// descriptor is never closed here, since the runtime may have reused the number.
func proofFromFD(fd string) string {
	n, err := strconv.Atoi(fd)
	if err != nil || n < 3 {
		return ""
	}
	b := make([]byte, 64)
	k, err := unix.Pread(n, b, 0)
	if err != nil || k <= 0 {
		return ""
	}
	token := strings.TrimSpace(string(b[:k]))
	if !report.ValidToken(token) {
		return ""
	}
	unix.CloseOnExec(n)
	return token
}

// proofEnv is env for a devopsy this one starts whose stderr goes to the session as it came
// (inherited, errOut): the session's token as its variable (report.WithProof). One whose answer
// is held, parsed or folded into a message gets none: its frames would land in words.
func proofEnv(env []string) []string { return report.WithProof(env, sessionProof) }

// dockerEnv is env for docker, a docker this devopsy execs, or runs with its stderr inherited, whose
// stderr goes to the session as it came (one it runs on errOut goes through dockerSaying): the
// session's token (proofEnv) when it is the door's client (a project user's, doorClient), whose
// lines and the door's are devopsy's own and which takes it out before it runs the real docker or
// compose; none for Docker itself, which passes a variable a compose file or a -e names into a
// container.
func dockerEnv(docker string, env []string) []string {
	if doorClient(docker) {
		return proofEnv(env)
	}
	return report.WithProof(env, "")
}

// dockerSaying sets cmd, a docker this devopsy runs (docker, a name PATH finds or a path), to say
// what it says on errOut, with env, and is what makes its error once it ran (ran, after its
// Wait). Docker itself runs with no token (dockerEnv), its stderr errOut. The door's client
// (doorClient) gets a token of its own, its stderr read apart (report.Passing), so a line it or
// the door proved goes on as this devopsy's own, and a failure one of them said in an error line
// (the door's refusal of a request) is a said one (report.Passed.Failed): whatever this devopsy
// says of it then is its outcome, info, never a second error.
func dockerSaying(cmd *exec.Cmd, docker string, env []string) (ran func(error) error) {
	token := ""
	if doorClient(docker) {
		token, _ = report.NewToken()
	}
	// Docker itself, or a client no token was made for: dockerEnv's, its lines going on as they came.
	if token == "" {
		cmd.Env, cmd.Stderr = dockerEnv(docker, env), errOut
		return func(err error) error { return err }
	}
	p := report.Passing(errOut)
	r := report.NewProofReader(p).Token(token)
	cmd.Env, cmd.Stderr = report.WithProof(env, token), r
	return func(err error) error {
		r.Flush()
		return p.Failed(err)
	}
}

// syncExecEnv is env for a --sync-exec this devopsy starts, its stderr childErr: on one server
// the session's token (proofEnv), the child's devopsy saying its lines in this session; across
// servers none, the child's server's lines coming through the relay of childErr.
func syncExecEnv(env []string) []string {
	if os.Getenv(remote.SyncToEnv) != "" {
		return report.WithProof(env, "")
	}
	return proofEnv(env)
}

// handProof is env for a file of the project's this devopsy starts or execs, its stderr the
// session's as it came (a project's command, a release step's devopsy): the session's token at a
// descriptor (proofFile, report.ProofFDEnv), never its variable, so a devopsy it calls proves its
// lines while its --say, holding no token from a variable (sayProof), says the caller's words.
// proof, nil with no token, stays open until the exec or the run ends (runtime.KeepAlive). With
// nothing to hold the token, the file runs without it, said in one warning: the proof of a line
// never stops a command (one freeing a full disk), whose devopsy's lines then show unproven.
func handProof(env []string) (out []string, proof *os.File) {
	env = report.WithProof(env, "")
	proof, err := proofFile()
	if err != nil {
		report.Warn("the session's token was not handed to this command: the lines of a devopsy it calls show as the server's output", report.Default().Words(err))
	}
	if proof == nil {
		return env, nil
	}
	return append(env, report.ProofFDEnv+"="+strconv.Itoa(int(proof.Fd()))), proof
}

// proofFile is the session's token at a descriptor a project's file this devopsy execs inherits,
// nil with no token (carryProof): a devopsy that file calls reads it there (report.ProofFDEnv),
// and Docker and compose, which this devopsy execs with neither, get nothing.
func proofFile() (*os.File, error) {
	if sessionProof == "" {
		return nil, nil
	}
	return carryProof(sessionProof, memProof, tempProof)
}

// carryProof is token in the first of carriers that holds it, each a file left open across an
// exec, its error naming each carrier's failure when none did. A carrier that does not exist here
// (memProof off Linux) gives neither file nor error.
func carryProof(token string, carriers ...func(token string) (*os.File, error)) (*os.File, error) {
	var errs []error
	for _, carry := range carriers {
		f, err := carry(token)
		if f != nil {
			return f, nil
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) == 0 {
		return nil, errors.New("no file can hold it here")
	}
	return nil, errors.Join(errs...)
}

// tempProof is token in an unlinked file of the temp directory, its descriptor left open across an
// exec: where no memory file can be made (memProof).
func tempProof(token string) (*os.File, error) {
	f, err := os.CreateTemp("", "devopsy-proof-")
	if err != nil {
		return nil, err
	}
	_ = os.Remove(f.Name())
	if _, err := f.WriteString(token); err != nil {
		f.Close()
		return nil, err
	}
	if _, err := unix.FcntlInt(f.Fd(), unix.F_SETFD, 0); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
