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
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/uids"
)

func init() { cli.ClaimUIDs = claimUIDs }

// claimUIDs looks up a release's two uids and its project id: a project user asks the door,
// which holds the claims and the ids; the deploy user looks the uids up in root's claims
// directory itself, and its project has no id. Either's wait that gave up is left unmarked: a
// load comes before a typed command's first change, which marks it there (main, lockGaveUp), but
// a hidden step's load may come after one (a finish after a complete copy, a settle).
func claimUIDs(root string, env uids.Owner) (uint32, uint32, string, error) {
	if behindDoor() {
		return askDoorUIDs(filepath.Join(root, env.Project, env.Instance, env.Env))
	}
	e, p, err := claimsStoreOn(root, env).LookupPair(env)
	return e, p, "", err
}

// claimsStore is the claims directory under root, its waits announced and bounded and the
// host's own ids never taken.
func claimsStore(root string) uids.Store { return claimsStoreOn(root, uids.Owner{}) }

// claimsStoreOn is claimsStore for a caller that knows the environment it waits for (env, none
// for a zero Owner): a wait it gives up is a note on that environment (boundedWait's env),
// never on the release the working directory is in.
func claimsStoreOn(root string, env uids.Owner) uids.Store {
	s := uids.StoreAt(root)
	s.Wait = func(lock, what string, try func() (bool, error)) (func(), error) {
		return heldWait(claimsWait(lock, env), what, try, nil)
	}
	return s
}

// claimsWait is claimsStoreOn's wait on lock for env.
func claimsWait(lock string, env uids.Owner) boundedWait {
	return boundedWait{lock: lock, env: ownerEnv(env)}
}

// heldWait is a claims store's wait, w through try under b (a request's shared bound, nil for
// none), said on the default logger, the door's output held once the lock is taken until the
// store runs release (lockHold): the claims' lock is every tenant's.
func heldWait(w boundedWait, what string, try func() (bool, error), b *sharedBound) (release func(), err error) {
	h := holdOn(report.Default())
	return h.let, h.waiter(context.Background(), b.under(w), report.Default())(what, try)
}

// ownerEnv is an environment's owner as an activity line's env (<project>/[<instance>/]<env>),
// "" for a project's or none.
func ownerEnv(o uids.Owner) string {
	if o.Env == "" {
		return ""
	}
	return door.EnvPath(o)
}

// claimsStoreWithin is claimsStore for a door ask's side: its waits, one after another (a free's
// start locks and the claims' lock, a lookup's two claims), share one bound of total
// (sharedBound), so the door never waits on past its caller's doorAskWait.
func claimsStoreWithin(root string, total time.Duration) uids.Store {
	return claimsStoreUnder(root, newSharedBound(total))
}

// claimsStoreUnder is claimsStore with its waits under b, a bound the request's other waits
// share (a judge's), claimsStore itself for none.
func claimsStoreUnder(root string, b *sharedBound) uids.Store {
	if b == nil {
		return claimsStore(root)
	}
	s := uids.StoreAt(root)
	s.Wait = func(lock, what string, try func() (bool, error)) (func(), error) {
		return heldWait(boundedWait{what: what, lock: lock}, what, try, b)
	}
	return s
}

// askDoorUIDs asks the door's "uids" request for the environment at base, through
// doorAnswered, its cap and its deadline: one call for the uids and the project's id. A
// refusal the door said is the outcome, of its kind (doorSaid), so a check exits by it as by
// its judge's (kindExit).
func askDoorUIDs(base string) (uint32, uint32, string, error) {
	out, err := doorAnswered(true, 64, doorAskWait, "uids", base)
	if k, ok := exitKind(err); ok {
		return 0, 0, "", doorSaid("the door gave none", k)
	}
	if err != nil {
		return 0, 0, "", fmt.Errorf("the door gave no uids: %w", err)
	}
	return parseUIDsAnswer(string(out))
}

// parseUIDsAnswer reads the door's answer to "uids": the environment's uid and its project's,
// then the project's id when it has one (door.ValidProjectID), on one line.
func parseUIDsAnswer(s string) (uint32, uint32, string, error) {
	fields := strings.Fields(s)
	if len(fields) != 2 && len(fields) != 3 {
		return 0, 0, "", fmt.Errorf("%q is no pair of uids", strings.TrimSpace(s))
	}
	var got [2]uint32
	for i, f := range fields[:2] {
		n, err := uids.ParseUID(f)
		if err != nil {
			return 0, 0, "", err
		}
		got[i] = n
	}
	id := ""
	if len(fields) == 3 {
		if id = fields[2]; !door.ValidProjectID(id) {
			return 0, 0, "", fmt.Errorf("the door's %q is no project id", id)
		}
	}
	return got[0], got[1], id, nil
}

// uids answers "uids <environment directory>": the environment's uid and its project's, the
// owners read from where the environment is in the caller's tree (never from the caller's
// words or files), claimed in the deploy user's claims directory, then the project's id as the
// request's start read it, while it has one (its file is the deploy user's). Nothing else is
// said.
func (s *doorSide) uids(base string) int {
	envOwner, err := s.ownerAt(base)
	if err != nil {
		return s.refused(err)
	}
	if s.uidRoot == "" {
		return s.refused(errors.New("refused: the server has no uid claims"))
	}
	e, p, err := claimsStoreWithin(s.uidRoot, waitBound).LookupPair(envOwner)
	if err != nil {
		return s.refused(fmt.Errorf("refused: the uids of %s: %w", door.EnvPath(envOwner), err))
	}
	if s.projectID != "" {
		fmt.Println(e, p, s.projectID)
	} else {
		fmt.Println(e, p)
	}
	return 0
}

// uidClaims answers "uid-claims", for a project user's --server-info: the claims of the
// caller's project the door read at the request's start (Store.ListOf, its project's alone),
// one "<owner> <uid>" line each. It claims nothing: a report changes nothing.
func (s *doorSide) uidClaims(w io.Writer) int {
	for _, c := range s.claims {
		fmt.Fprintln(w, c.Owner, c.UID)
	}
	return 0
}

// doorClaimsWait bounds a project user's wait for the door's claims: sudo, the door's checks
// and a read of the claims directory, which takes no lock.
const doorClaimsWait = 30 * time.Second

// askDoorClaims asks the door's "uid-claims" request quietly through doorAnswered, its cap and
// its deadline, for a project user's --server-info, which goes on past a refusal: what fails is
// the one claim that says it, in its words (report.Logger.Words), the door's error line said
// first as a warning.
func askDoorClaims() []remote.UIDClaim {
	out, err := doorAnswered(false, 1<<20, doorClaimsWait, "uid-claims")
	if err != nil {
		return []remote.UIDClaim{{Bad: "the door gave none: " + report.Default().Words(err)}}
	}
	claims, err := parseUIDClaims(string(out))
	if err != nil {
		return []remote.UIDClaim{{Bad: "the door's answer: " + err.Error()}}
	}
	return claims
}

// parseUIDClaims reads the door's "uid-claims" answer, each line an owner and its uid.
func parseUIDClaims(s string) ([]remote.UIDClaim, error) {
	var out []remote.UIDClaim
	for line := range strings.Lines(s) {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, fmt.Errorf("%q is no claim", strings.TrimSpace(line))
		}
		o, err := uids.ParseOwner(fields[0])
		if err != nil {
			return nil, err
		}
		uid, err := uids.ParseUID(fields[1])
		if err != nil {
			return nil, err
		}
		out = append(out, remote.UIDClaim{Owner: o.String(), UID: uid, Name: o.String()})
	}
	return out, nil
}

// ownerAt is the owner of the environment at base in the caller's tree: <tree>/<environment>
// or <tree>/<instance>/<environment>, the project the policy's.
func (s *doorSide) ownerAt(base string) (uids.Owner, error) {
	real, err := s.Real(base)
	if err != nil {
		return uids.Owner{}, err
	}
	if _, err := s.policy.NameOf(real); err != nil {
		return uids.Owner{}, err
	}
	rel, _ := strings.CutPrefix(real, strings.TrimRight(s.policy.Tree, "/")+"/")
	parts := strings.Split(rel, "/")
	instance := ""
	if len(parts) == 2 {
		instance = parts[0]
	}
	o, err := uids.EnvOwner(s.policy.Project, instance, parts[len(parts)-1])
	if err != nil {
		return uids.Owner{}, fmt.Errorf("refused: %w", err)
	}
	return o, nil
}

// projectClaims are the claims of project in s, none when it has no directory yet.
func projectClaims(s uids.Store, project string) ([]uids.Claim, error) { return s.ListOf(project) }

// claimedUIDs are every uid project's claims hold: what an owner of its data may be.
func claimedUIDs(claims []uids.Claim) []uint32 {
	var out []uint32
	for _, c := range claims {
		out = append(out, c.UID)
	}
	return out
}

// envUID is the uid the environment of compose name name runs as, its own claim's among the
// project's claims (DEVOPSY_UID): never its project's, which no container runs as alone.
func envUID(claims []uids.Claim, name string) (uint32, bool) {
	for _, c := range claims {
		if c.Bad == "" && c.Owner.Env != "" && c.Owner.ComposeName() == name {
			return c.UID, true
		}
	}
	return 0, false
}

// dirOwners are the environments of project a request's directory real, in its tree tree,
// is of, those claims holds whose compose name is name, the file's: <tree>/<environment>/...
// or <tree>/<instance>/<environment>/..., read from the path, never what a file's name picks
// alone, and never a name the directory is not: a --destroy takes an environment's
// containers down by its name, so a container on its uid under another would outlive its free.
func dirOwners(project, tree, real, name string, claims []uids.Claim) []uids.Owner {
	o, ok := door.EnvOfDir(project, tree, real, name)
	if !ok || !slices.ContainsFunc(claims, func(c uids.Claim) bool { return c.Owner == o }) {
		return nil
	}
	return []uids.Owner{o}
}

// uidsOfOwners are what a container of those environments may run as: each one's uid and its
// project's, from claims.
func uidsOfOwners(claims []uids.Claim, owners []uids.Owner) []uint32 {
	var out []uint32
	for _, o := range owners {
		for _, c := range claims {
			if c.Owner == o || c.Owner == o.ProjectOf() {
				out = append(out, c.UID)
			}
		}
	}
	return out
}

// freeUIDs frees env's claim, last in its --destroy: under env's start lock, exclusive, it
// takes down once more whatever a start made after the destroy's own down (down, by the
// environment's compose name), then removes the claim. An environment that holds no claim
// (never released, or freed by a cut destroy) takes nothing down: its flat compose name may
// be another project's. Then its project's claim, taking the project's start lock only when no
// environment of it holds one, so a sibling's start never holds up this free. Its waits are
// announced and bounded.
func freeUIDs(s uids.Store, env uids.Owner, gone func() error, down func(name string) error) error {
	lock, err := s.LockStart(env, syscall.LOCK_EX)
	if err != nil {
		return startHeld(err)
	}
	defer lock.Close()
	// Again under the lock: a release of it while the free waited for a start made it anew.
	if err := gone(); err != nil {
		return err
	}
	_, claimed, err := s.Read(env)
	if err != nil {
		return err
	}
	if claimed {
		if err := down(env.ComposeName()); err != nil {
			return fmt.Errorf("taking %s down before its uid goes: %w", env.ComposeName(), err)
		}
	}
	if err := s.Free(env, lock); err != nil {
		return err
	}
	project := env.ProjectOf()
	if left, err := s.EnvClaimsLeft(project); err != nil || left {
		return err
	}
	plock, err := s.LockStart(project, syscall.LOCK_EX)
	if err != nil {
		return startHeld(err)
	}
	defer plock.Close()
	_, err = s.FreeIfUnused(project, plock)
	return err
}

// startHeld is err, a wait for a start lock taken exclusive, with what holds it said where the
// wait gave up (waitEnded): a start there still running, which the free waits out.
func startHeld(err error) error {
	if !errors.As(err, new(waitEnded)) {
		return err
	}
	f := report.Wrapf(nil, "%w", err)
	f.Details = []string{"a start still holds it: a release, or a compose command a project user ran through the door"}
	return f
}

// downArgs take a compose project down by its name alone, whatever is left of it.
func downArgs(name string) []string {
	return []string{"compose", "-p", name, "down", "--volumes", "--remove-orphans"}
}

// runFreeUIDs is the hidden --free-uids <environment directory>: a --destroy's last step,
// once the environment is gone, which frees its uid claim, the project user's through the door.
func runFreeUIDs(args []string) int {
	if len(args) != 1 {
		return usage(nil, cli.WordsError(remote.FreeUIDsFlag, args, "<environment directory>"))
	}
	if behindDoor() {
		if _, err := doorAnswered(true, maxPath, doorAskWait, "free", args[0]); err != nil {
			return 1
		}
		return 0
	}
	r, err := remote.ReleaseSettings()
	if err != nil {
		return failErr(err)
	}
	env, err := ownerUnder(r.Root, args[0])
	if err != nil {
		return failErr(err)
	}
	gone := func() error {
		if _, err := os.Lstat(args[0]); err == nil {
			return fmt.Errorf("%s is still there: its --destroy removes it first", args[0])
		}
		return nil
	}
	if err := gone(); err != nil {
		return failErr(err)
	}
	if err := freeUIDs(claimsStoreOn(r.Root, env), env, gone, downByName(realDocker())); err != nil {
		return failErr(err)
	}
	return 0
}

// downByName takes a compose name down as the deploy user, docker its client, while anything
// is left of it (downIfLeft): a --destroy's free, and a project user's destroy.
func downByName(docker string) func(name string) error {
	out := func(args ...string) ([]byte, error) { return exec.Command(docker, args...).Output() }
	return downIfLeft(out, func(name string) error {
		c := exec.Command(docker, downArgs(name)...)
		// From /, which holds no compose file of anyone's: compose looks for one in its
		// directory and every parent.
		c.Dir, c.Stdout, c.Stderr = "/", errOut, errOut
		return c.Run()
	})
}

// downIfLeft is a free's down that runs only while a container, volume or network still
// carries compose's project label of the name: the destroy's own down took the rest, and
// compose's down by name with nothing left says "No resource found to remove" in its own
// words. A listing that fails reads as something left, so the down runs.
func downIfLeft(docker func(args ...string) ([]byte, error), down func(name string) error) func(name string) error {
	return func(name string) error {
		f := "label=com.docker.compose.project=" + name
		for _, args := range [][]string{{"ps", "-aq", "--filter", f}, {"volume", "ls", "-q", "--filter", f}, {"network", "ls", "-q", "--filter", f}} {
			if out, err := docker(args...); err != nil || len(bytes.TrimSpace(out)) > 0 {
				return down(name)
			}
		}
		return nil
	}
}

// ownerUnder is the owner of the environment directory base under the release root root:
// <root>/<project>/[<instance>/]<environment>.
func ownerUnder(root, base string) (uids.Owner, error) {
	rel, err := filepath.Rel(root, filepath.Clean(base))
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if err != nil || !filepath.IsAbs(base) || len(parts) < 2 || len(parts) > 3 {
		return uids.Owner{}, fmt.Errorf("%s is no environment directory under the release root %s", base, root)
	}
	instance := ""
	if len(parts) == 3 {
		instance = parts[1]
	}
	return uids.EnvOwner(parts[0], instance, parts[len(parts)-1])
}

// free answers "free <environment directory>": a project user's --destroy's last step, for an
// environment of its tree that is gone, its owner read from where it was (ownerAt), never from
// the caller's words, and its compose name taken down through the door's own checked down;
// then its emptied mnt in the door's space goes.
func (s *doorSide) free(base string) int {
	env, err := s.ownerAt(base)
	if err != nil {
		return s.refused(err)
	}
	real, _ := s.Real(base)
	gone := func() error {
		if s.IsDir(real) {
			return fmt.Errorf("refused: %s is still there: its --destroy removes it first", base)
		}
		return nil
	}
	if err := gone(); err != nil {
		return s.refused(err)
	}
	name := env.ComposeName()
	if left, err := dataLeft(s.policy.Mnt(name)); err != nil || left {
		return s.refused(fmt.Errorf("refused: %s still has its data (%s): its --destroy removes it first", name, s.policy.Mnt(name)))
	}
	if s.uidRoot == "" {
		return s.refused(errors.New("refused: the server has no uid claims"))
	}
	docker := func(args ...string) ([]byte, error) { return s.docker(args...).Output() }
	down := downIfLeft(docker, func(name string) error {
		argv, env, err := s.checkedDown(name, []string{"--volumes", "--remove-orphans"})
		if err != nil {
			return err
		}
		c := exec.Command(s.real, argv[1:]...)
		// Both through the door's output, one writer so exec.Cmd gives them one pipe.
		out := doorErrs()
		c.Env, c.Dir, c.Stdout, c.Stderr = env, "/", out, out
		return c.Run()
	})
	if err := freeUIDs(claimsStoreWithin(s.uidRoot, waitBound), env, gone, down); err != nil {
		return s.refused(fmt.Errorf("refused: freeing the uid of %s: %w", name, err))
	}
	// Its mnt, which the --destroy emptied and left, goes once empty: rmdir fails on anything
	// in it (a start's since the free, under a claim of its own), which then stays.
	if err := syscall.Rmdir(s.policy.Mnt(name)); err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTEMPTY) && !errors.Is(err, syscall.EEXIST) {
		report.SayErr(report.WarnLevel, fmt.Errorf("the emptied %s stays: %w", s.policy.Mnt(name), err))
	}
	return 0
}

// holdStartLocks takes, shared, the start locks of the environment plan starts containers of
// and of its project, then reads their claims again under them: a --destroy frees a claim only
// with its lock exclusive, so what the load set either holds until compose ends or the start
// fails here. The locks are close-on-exec until keepAcrossExec.
func holdStartLocks(plan *cli.Plan) ([]*uids.Lock, error) {
	s := claimsStoreOn(plan.UIDRoot, plan.UIDOwner)
	locks, err := s.LockShared(plan.UIDOwner)
	if err != nil {
		return nil, err
	}
	for k, o := range map[string]uids.Owner{cli.UIDEnv: plan.UIDOwner, cli.ProjectUIDEnv: plan.UIDOwner.ProjectOf()} {
		uid, ok, err := s.Read(o)
		if err != nil || !ok || envValue(plan.Env, k) != strconv.FormatUint(uint64(uid), 10) {
			closeLocks(locks)
			return nil, fmt.Errorf("the uid claim of %s changed as it started (a --destroy meanwhile?): run it again", o)
		}
	}
	return locks, nil
}

func closeLocks(locks []*uids.Lock) { uids.CloseAll(locks) }

// keepAcrossExec hands the locks to what the exec runs, right before it.
func keepAcrossExec(locks []*uids.Lock) error {
	for _, l := range locks {
		if err := l.KeepAcrossExec(); err != nil {
			return err
		}
	}
	return nil
}

// startLocks takes, shared, the start locks of the environments a request's directory real
// and its file's name are of (dirOwners) and of their projects, then reads the project's claims again under them,
// for the check and the exec that follow, and the owners then: a --destroy frees a claim only
// with its lock exclusive. When the owners changed in between (one claimed or freed
// meanwhile), it takes them again, three takes in all, then refuses for now (forNow). A side
// with no claims directory (a test's) takes none.
func (s *doorSide) startLocks(real, name string) ([]uids.Owner, []*uids.Lock, error) {
	owners := dirOwners(s.policy.Project, s.policy.Tree, real, name, s.claims)
	if s.uidRoot == "" {
		return owners, nil, nil
	}
	store := claimsStoreUnder(s.uidRoot, s.bound)
	for range 3 {
		locks, err := store.LockShared(owners...)
		if err != nil {
			return nil, nil, err
		}
		claims, err := projectClaims(store, s.policy.Project)
		if err != nil {
			closeLocks(locks)
			return nil, nil, err
		}
		s.claims = claims
		now := dirOwners(s.policy.Project, s.policy.Tree, real, name, claims)
		if slices.Equal(now, owners) {
			return owners, locks, nil
		}
		closeLocks(locks)
		owners = now
	}
	return nil, nil, forNow{errors.New("its claims kept changing: run it again")}
}

// uidFacts are the claims under root, for --server-info: the directory, and each entry.
func uidFacts(root string) (string, []remote.UIDClaim) {
	s := claimsStore(root)
	claims, err := s.List()
	if err != nil {
		return s.Dir, []remote.UIDClaim{{Name: s.Dir, Bad: err.Error()}}
	}
	var out []remote.UIDClaim
	for _, c := range claims {
		if c.Bad != "" {
			out = append(out, remote.UIDClaim{Name: c.Name, Bad: c.Bad})
			continue
		}
		out = append(out, remote.UIDClaim{Owner: c.Owner.String(), UID: c.UID, Name: c.Name})
	}
	return s.Dir, out
}

// staleUID says why claim c is left over, or nothing: an environment's whose environment is
// on the server no more (removed without --destroy), a project's with no environment claim of
// it left. A door project's tree is read as its user, which may answer nothing in time: with
// none of its environments listed, its claims are taken for live. With envs read only in part
// (unread), every environment's claim is.
func staleUID(c remote.UIDClaim, all []remote.UIDClaim, envs []remote.Environment, unread bool, door []string) string {
	o, err := uids.ParseOwner(c.Owner)
	if err != nil {
		return err.Error()
	}
	if o.Env != "" {
		path := filepath.ToSlash(filepath.Join(o.Project, o.Instance, o.Env))
		listed := false
		for _, e := range envs {
			if e.Path == path {
				return ""
			}
			listed = listed || strings.HasPrefix(e.Path, o.Project+"/")
		}
		if unread || slices.Contains(door, o.Project) && !listed {
			return ""
		}
		return "no environment " + path + " on the server"
	}
	for _, other := range all {
		if e, err := uids.ParseOwner(other.Owner); err == nil && e.Env != "" && e.ProjectOf() == o {
			return ""
		}
	}
	return "no environment of it holds a claim"
}

// dataLeft says whether dir, an environment's mnt in the door's space, still holds an entry:
// a --destroy empties it and leaves the directory.
func dataLeft(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return len(entries) > 0, err
}
