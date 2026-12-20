package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/pathlock"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/uids"
	"golang.org/x/sys/unix"
)

// A project user's compose command, judged and run by the door: what would start, its checks,
// its images and its labels.

// startAsk is what asks for a file's checks (startChecks): a compose request, its verb
// checked and a start's images judged before its vets, or a judge, which starts nothing, of
// the vets (judgeVets) or of the image labels (judgeImages).
type startAsk int

const (
	askCompose startAsk = iota
	judgeVets
	judgeImages
)

// startChecked is what startChecks leaves for the request: the real path of compose's project
// directory, the file's compose name, the start locks and the generation it holds (none for a
// verb that starts nothing), the file as compose gets it (checked), and answered when the
// request is answered already (a pull).
type startChecked struct {
	real, name string
	locks      []*uids.Lock
	gen        *pathlock.Lock
	checked    []byte
	answered   bool
}

// release lets go of the locks c holds, a judge's: a start hands them to compose instead.
func (c startChecked) release() {
	closeLocks(c.locks)
	if c.gen != nil {
		c.gen.Close()
	}
}

// startChecks are the checks a compose request and a judge share, in a start's order: the
// request's directory in the project's tree; for a verb that starts containers its start
// locks, then its project's generation while the door has vets; the verb itself (a compose
// request's alone); no container the door did not make (foreign); the file (door.CheckFile),
// what it binds of the release sealed only for a compose request (a judge's Paths keeps the
// real path, unsealed); the door's labels; at a start the images it runs, pinned into the file
// (mayStart, checkImageLabels: a compose request's and judgeImages'), and pull_policy never on
// every service; then the vets, on the file marshalled after all that (none for judgeImages).
// A vet is given the same environment either way, so one policy judges both: what differs on
// its stdin is the door's (a pin of image:, a sealed bind's source). A pull is answered here,
// after the file's check. Its code is the request's exit, 0 to go on, said: a judge's by the
// kind of what refused it (doorExit), any other request's refusal (doorRefusal).
func (s *doorSide) startChecks(config string, file map[string]any, profiles, dir string, argv []string, ask startAsk) (c startChecked, code int) {
	// A claim's copy is a work directory too, which a door killed mid-start leaves.
	s.sweepWork()
	real, err := s.Real(dir)
	if err != nil {
		// Its user's read did not answer, what kept the door from telling, or the request's
		// time ran out for it, in Real's words.
		return c, s.refused(err)
	}
	if real != s.policy.Tree && !s.policy.InTree(real) {
		return c, s.refused(report.Refused(errors.New("refused: not this project's directory: " + dir)))
	}
	c.real = real
	// What its containers may run as: the claims of the environment the request's directory
	// is of, never one the file's name picks, read again under its start locks when it starts
	// containers, which compose then holds.
	c.name, _ = file["name"].(string)
	owners := dirOwners(s.policy.Project, s.policy.Tree, real, c.name, s.claims)
	// The environment every line of the request names, read from the path and name checked.
	if o, ok := door.EnvOfDir(s.policy.Project, s.policy.Tree, real, c.name); ok {
		s.writer.setEnv(o)
	}
	starts := door.StartsContainers(argv[0])
	if starts {
		if owners, c.locks, err = s.startLocks(real, c.name); err != nil {
			// By its kind: a wait that gave up, its claims that kept changing, or that did not read.
			return c, s.refused(fmt.Errorf("refused: the start locks of %s: %w", real, err))
		}
		// The project's current generation, before its vets, kept to compose's end as the start
		// locks are: a vet may wait for the starts of a generation to end.
		if len(s.vets) > 0 {
			if c.gen, err = s.gens.take(s.policy.Project); err != nil {
				return c, s.startFailed(err)
			}
		}
	}
	s.policy.UIDs = uidsOfOwners(s.claims, owners)
	s.policy.ImageMode = sync.OnceValues(func() (bool, error) { return s.imageMode(real) })
	if ask == askCompose {
		if err := s.policy.CheckVerb(argv); err != nil {
			return c, s.refused(err)
		}
	}
	if err := s.foreign(); err != nil {
		return c, s.refused(err)
	}
	s.policy.Vets = nil
	for _, v := range s.vets {
		s.policy.Vets = append(s.policy.Vets, v.Label)
	}
	var paths door.Paths = s
	if ask != askCompose {
		paths = unsealed{s}
	}
	if refused := door.CheckFile(file, s.policy, argv[0], paths); len(refused) > 0 {
		return c, s.refusedLabels(refusals(refused), refused...)
	}
	if argv[0] == "pull" {
		c.answered = true
		return c, s.pull(config, file, profiles, dir, real, argv)
	}
	s.policy.Label(file)
	// The image check pins what it checked into the file (startImage), so the file compose
	// gets, and the vets judge, is marshalled after it.
	if starts {
		if ask != judgeVets {
			may, err := s.mayStart(file, profiles, dir, argv)
			if err != nil {
				return c, s.refused(err)
			}
			if err := s.checkImageLabels(file, config, may); err != nil {
				return c, s.refusedLabels(err, err)
			}
		}
		// What starts is the image claimed: one gone in the moment since fails the start, never
		// pulled by Docker's daemon, which contacts no registry a project names.
		services, _ := file["services"].(map[string]any)
		for _, svc := range services {
			if m, ok := svc.(map[string]any); ok {
				m["pull_policy"] = "never"
			}
		}
	}
	if ask == judgeImages {
		return c, 0
	}
	if c.checked, err = json.Marshal(file); err != nil {
		return c, s.refused(err)
	}
	if starts {
		for _, v := range s.vets {
			if !carriesLabel(file, v.Label) {
				continue
			}
			if code := s.vet(v, c.checked); code != 0 {
				return c, code
			}
		}
	}
	return c, 0
}

// unsealed is the door's Paths for a judge, which seals nothing: a read-only bind of the
// release keeps its real path, which is all a vet sees of it.
type unsealed struct{ *doorSide }

func (unsealed) Seal(path string) (string, error) { return path, nil }

// judge is a start's checks with nothing started (startChecks): `up` naming no service, on a
// file rendered as its `up` would be, in its project directory dir, with its profiles. Without
// images it runs the vets, skipping the image labels, and with images it judges the image
// labels of what the `up` would start (mayStart, checkImageLabels, claiming as a start does)
// and runs no vet. It seals nothing, makes no entry, builds nothing and execs nothing, its
// locks let go as it returns: its answer is its exit, 0 when a start would pass, else the kind
// of what refused it (doorExit).
func (s *doorSide) judge(config string, file map[string]any, profiles, dir string, images bool) int {
	// A judge answers by kind (answersByKind), as begin sets it for the request.
	s.judging, s.byKind = true, true
	ask := judgeVets
	if images {
		ask = judgeImages
	}
	c, code := s.startChecks(config, file, profiles, dir, []string{"up"}, ask)
	c.release()
	return code
}

// compose checks a rendered file and a verb, and runs compose on the checked file:
// an unlinked file, so nothing of a project's environment stays on disk, with no .env,
// in the release it says it is from, since devopsy reads compose's working_dir.
func (s *doorSide) compose(config string, file map[string]any, profiles, dir string, argv []string) int {
	if len(argv) == 0 {
		return s.refused(errors.New("refused: no compose command"))
	}
	// Out of the file before anything reads it: the values of what exec or run names alone,
	// for compose's environment, the door's and DOCKER_CONFIG (composeEnv).
	values, err := door.TakeEnvValues(file, s.env)
	if err != nil {
		return s.refused(err)
	}
	s.policy.EnvValues = values
	// What only a compose at its floor runs as the door checks it, refused before anything of
	// the start (a claim, a vet) changes, read under the environment compose then runs with.
	if what := floorAsked(argv[0], file, values); what != "" {
		env, err := s.composeEnv(config, argv[0] == "build")
		if err != nil {
			return s.refused(err)
		}
		if err := s.composeAtFloor(env, what); err != nil {
			return s.refused(err)
		}
	}
	c, code := s.startChecks(config, file, profiles, dir, argv, askCompose)
	if c.answered || code != 0 {
		return code
	}
	real, name, locks, gen, checked := c.real, c.name, c.locks, c.gen, c.checked
	starts := door.StartsContainers(argv[0])
	if starts {
		// The checked file's sources are real paths already.
		same := func(p string) (string, error) { return p, nil }
		if err := s.bindEntries(file, name, same); err != nil {
			return s.refused(err)
		}
	}
	if argv[0] == "up" {
		s.pruneSealed()
	}
	// Ahead of the file's descriptor, which every process the compare starts would inherit.
	if door.KeepsSealed(argv[0]) {
		s.warnSealed(file, argv, real)
	}
	env, err := s.composeEnv(config, argv[0] == "build")
	if err != nil {
		return s.refused(err)
	}
	// A build holds its builder's lock shared, kept across the exec as the start locks are,
	// so its stopper stops the builder once the build and every child of it are gone.
	var built *pathlock.Lock
	if argv[0] == "build" {
		b, err := s.builder()
		if err != nil {
			return s.refused(err)
		}
		env = append(slices.Clone(env), b...)
		// Ahead of the file's descriptor, which the stopper would otherwise inherit.
		if built, err = useBuilder(s.policy.Space, s.policy.Project, devopsyPath(), s.env, s.builderTiming()); err != nil {
			return s.refused(fmt.Errorf("refused: %w", err))
		}
	}
	// Compose resolves a variable named alone in its file of variables, holding the values
	// handed over and nothing else, never the project's .env.
	envFile := "/dev/null"
	if len(values) > 0 {
		var b strings.Builder
		for _, k := range slices.Sorted(maps.Keys(values)) {
			b.WriteString(cli.DotenvLine(k, values[k]) + "\n")
		}
		efd, err := unlinkedFile([]byte(b.String()))
		if err != nil {
			return s.refused(err)
		}
		envFile = fmt.Sprintf("/dev/fd/%d", efd)
	}
	fd, err := unlinkedFile(checked)
	if err != nil {
		return s.refused(err)
	}
	cmd := slices.Concat([]string{"docker", "compose", "-p", name, "--project-directory", dir, "--env-file", envFile, "-f", fmt.Sprintf("/dev/fd/%d", fd)}, profileArgs(profiles))
	if err := s.stillAsked(); err != nil {
		return s.refused(fmt.Errorf("refused: %w", err))
	}
	if err := keepAcrossExec(locks); err != nil {
		return s.refused(err)
	}
	for _, l := range []*pathlock.Lock{built, gen} {
		if l != nil {
			if err := l.KeepAcrossExec(); err != nil {
				return s.refused(err)
			}
		}
	}
	// Its line, last before the exec, as main's is past its start locks.
	if err := s.composeFact(file, real, argv); err != nil {
		return s.refused(err)
	}
	err = execDecided(s.real, append(cmd, argv...), env)
	// The locks' descriptors stay open up to the exec (main's KeepAlive says why).
	runtime.KeepAlive(locks)
	runtime.KeepAlive(built)
	runtime.KeepAlive(gen)
	return s.refused(err)
}

// doorStops are the terminal's stop signals, which the door takes until it execs.
var doorStops = []os.Signal{syscall.SIGTSTP, syscall.SIGTTIN, syscall.SIGTTOU}

// holdStops keeps its caller's terminal from stopping the door between a check and its use,
// which would stretch every window between them, caught (catchSignals), so compose's Ctrl-Z is
// compose's once the door execs it (devopsy replaces itself).
func holdStops() {
	catchSignals(doorStops...)
}

// execDecided execs what the door decided.
func execDecided(path string, argv, env []string) error {
	flushDoorOut()
	return syscall.Exec(path, argv, env)
}

// doorLimits lifts the limits the door's caller hands it through sudo, or refuses to run under
// one it cannot lift (doorUnlimited). Each soft limit is raised to its hard one, the open files'
// too, whose floor doorFewFiles checks once a refusal is logged.
func doorLimits() error {
	for _, u := range doorUnlimited {
		if err := raiseLimit(u.resource); err != nil {
			return err
		} else if l := limitOf(u.resource); l.Max != unix.RLIM_INFINITY {
			return &report.Failure{Msg: fmt.Sprintf("refused: the door runs with no %s limit, and cannot lift the hard limit it was called with", u.what),
				Remedies: []report.Remedy{report.Fix("run it from a login with no hard " + u.what + " limit; where the server sets that limit, ask the server's admin")}}
		}
	}
	// A raise the kernel refuses (macOS takes no soft limit past its own maximum) is judged by
	// the soft limit it leaves.
	_ = raiseLimit(unix.RLIMIT_NOFILE)
	return nil
}

// doorUnlimited are the limits the door runs without, by their words: under a file size limit
// its append to its refusals' log or the activity log would fail without a word (SIGXFSZ
// ignored or not); under a CPU time limit the kernel kills the process it recorded, the compose
// it execs, while that compose's child, its time counted anew, holds its locks.
var doorUnlimited = []struct {
	resource int
	what     string
}{{unix.RLIMIT_FSIZE, "file size"}, {unix.RLIMIT_CPU, "CPU time"}}

// doorFewFiles refuses a request whose open files, raised to its caller's hard limit
// (doorLimits), are fewer than doorOpenFiles: its activity lines' opens would fail and nothing
// else. The door checks it once its refusals' log is set, which a few files are enough for, so
// the refusal is logged as any other: a caller's limit never makes a refusal go unseen.
func doorFewFiles() error {
	if l := limitOf(unix.RLIMIT_NOFILE); l.Cur < doorOpenFiles {
		return fmt.Errorf("refused: the door runs with at least %d open files, and its caller's limit is %d", doorOpenFiles, l.Cur)
	}
	return nil
}

// doorOpenFiles is the fewest open files the door runs with (doorLimits): a request holds its
// locks, its rendered file, the logs and what it runs, a few dozen at most; a read of the
// activity log holds every rotated file at once (activity.Scan), up to 366 with the default
// retention, one it cannot open past its limit a file that did not read (report.ActivityUnread).
const doorOpenFiles = 256

// raiseLimit raises resource's soft limit to its hard one.
func raiseLimit(resource int) error {
	var l unix.Rlimit
	if err := unix.Getrlimit(resource, &l); err != nil {
		return err
	}
	if l.Cur != l.Max {
		l.Cur = l.Max
		return unix.Setrlimit(resource, &l)
	}
	return nil
}

// limitOf is resource's limit, as it is now (both 0 when it cannot be read).
func limitOf(resource int) unix.Rlimit {
	var l unix.Rlimit
	_ = unix.Getrlimit(resource, &l)
	return l
}

// floorAsked names what of verb's, its file and the values handed over only a compose at its
// floor runs as the door checks it (composeAtFloor), "" for nothing.
func floorAsked(verb string, file map[string]any, values map[string]string) string {
	switch {
	case len(values) > 0:
		return "a variable named alone"
	case verb == "build" && door.HasContexts(file):
		return "a build with contexts"
	}
	return ""
}

// composeAtFloor refuses what, a request only a compose at its floor (dockerFloors) runs as
// the door checked it, on the compose env runs below it or of a version it cannot read (Docker
// finds compose in $DOCKER_CONFIG/cli-plugins first, so another DOCKER_CONFIG may be another
// compose): one before reads a build context service:<name> as a path in the project's
// directory, the project user's to make, which its client then reads with the deploy user's
// rights, and takes every name of a file of variables into its own environment, where compose
// and its libraries read them as the deploy user's settings (a TZ naming a path opens that
// path). A server's release checks the floor too, but a project user asks the door on any
// server it has.
func (s *doorSide) composeAtFloor(env []string, what string) error {
	if err := floorError(dockerFloor(s.real, env, floorCompose)); err != nil {
		return fmt.Errorf("refused: %s: %w", what, err)
	}
	return nil
}

// downProject takes this project's compose name down by that name alone, no file to
// check: compose finds what it holds by its own label (composeDownProject).
func (s *doorSide) downProject(name string, flags []string) int {
	argv, env, err := s.checkedDown(name, flags)
	if err != nil {
		return s.refused(err)
	}
	err = execDecided(s.real, argv, env)
	return s.refused(err)
}

// checkedDown is a down of this project's compose name by that name alone, checked in
// checkedProjectDown's order, its flags a down's, the caller still asking; its command line
// (docker first) and environment, for a run from /, which holds no compose file of anyone's:
// compose looks for one in its directory and every parent, and a down by name runs with none.
// One check for the request and for a --destroy's free.
func (s *doorSide) checkedDown(name string, flags []string) (argv, env []string, err error) {
	down := append([]string{"down"}, flags...)
	err = checkedProjectDown(s.policy, s.docker, name, func() error { return s.policy.CheckVerb(down) }, func() error {
		if env, err = s.composeEnv("", false); err != nil {
			return err
		}
		if err := os.Chdir("/"); err != nil {
			return err
		}
		if err := s.stillAsked(); err != nil {
			return fmt.Errorf("refused: %w", err)
		}
		// Its line, on the environment whose claim holds the name, before the down.
		l := s.writer.line(activity.KindCompose)
		l.Env = s.writer.envOf(envOfName(s.claims, name))
		l.Verb, l.Flags = "down", flagsOf(down)
		if err := s.factFirst(l); err != nil {
			return err
		}
		argv = append([]string{"docker", "compose", "-p", name}, down...)
		return nil
	})
	if err != nil {
		return nil, nil, refusal(err)
	}
	return argv, env, nil
}

// checkedProjectDown is a down of a project user's compose name by that name alone, the door's
// (checkedDown) and a destroy's (userDestroy.down), its checks in their one order: the name the
// project's (Policy.OwnName), what its caller checks or clears next (the door's flags, the
// destroy's removeLeft of devopsy's own containers of the name, which a cut sync or import
// leaves writing into its mnt), no container under the project's names the door did not make
// (foreignUnder, read through docker), then down.
func checkedProjectDown(p door.Policy, docker func(args ...string) *exec.Cmd, name string, next, down func() error) error {
	if !p.OwnName(name) {
		return errors.New("refused: not this project's name: " + name)
	}
	if err := next(); err != nil {
		return err
	}
	if err := foreignUnder(p, docker); err != nil {
		return err
	}
	return down()
}

// mayStart is the services a start (argv) can start, door.MayStart under the request's
// profiles, read with compose's own config (activeServices); nil, every service, when none is
// under a profile, which asks compose nothing.
func (s *doorSide) mayStart(file map[string]any, profiles, dir string, argv []string) (map[string]bool, error) {
	if !door.Profiled(file) {
		return nil, nil
	}
	active, err := s.activeServices(file, profiles, dir)
	if err != nil {
		return nil, err
	}
	return door.MayStart(file, active, argv), nil
}

// releaseOf is the release a request's directory real is in, by its path under tree:
// <tree>/[<instance>/]<environment>/releases/<id>/code, or a directory below it, where devopsy
// finds its project too. ok false for any other directory.
func releaseOf(tree, real string) (rel string, ok bool) {
	under, found := strings.CutPrefix(real, strings.TrimRight(tree, "/")+"/")
	if !found {
		return "", false
	}
	parts := strings.Split(under, "/")
	for i := 1; i <= 2 && i+2 < len(parts); i++ {
		if parts[i] == "releases" && parts[i+1] != "" && parts[i+2] == "code" {
			return filepath.Join(append([]string{tree}, parts[:i+2]...)...), true
		}
	}
	return "", false
}

// imageMode says whether real, a request's directory, is in a release in image mode
// (releaseOf), its record read as the project user (doorAnswer: the deploy user never reads
// the project's tree, whose user can make the record a FIFO); build mode, devopsy's default,
// for any other directory or a release with no record (doorReadNone). A record whose read
// failed, the request's time ending it included (waitOr), is an error, which refuses
// (door.Policy.ImageMode): a mode guessed would judge a release in another mode than it runs
// in, passing what its start refuses or refusing what it passes.
func (s *doorSide) imageMode(real string) (bool, error) {
	rel, ok := releaseOf(s.policy.Tree, real)
	if !ok {
		return false, nil
	}
	record := filepath.Join(rel, images.RecordFile)
	out, err := doorAnswer(s.read("cat", record), maxRecord, s.bound.cut("reading the release's record", doorReadWait))
	if ee := (*exec.ExitError)(nil); errors.As(err, &ee) && ee.ExitCode() == doorReadNone {
		return false, nil
	}
	if err != nil {
		return false, waitOr(err, fmt.Errorf("cannot read %s", record))
	}
	return images.ModeIn(out) == images.ModeImage, nil
}

// checkImageLabels refuses an image that labels its containers with what devopsy or a
// proxy reads: a build's or an image's LABEL lands in a container's labels, past any check
// of a file's. It also decides the image compose runs, written into the file (startImage):
// one compose must not resolve again after this check. It judges the services the start can
// start (may, mayStart; nil is every one): a profile's build no release built is not there,
// and compose starts nothing outside them.
func (s *doorSide) checkImageLabels(file map[string]any, config string, may map[string]bool) error {
	services, _ := file["services"].(map[string]any)
	for _, svc := range slices.Sorted(maps.Keys(services)) {
		if may != nil && !may[svc] {
			continue
		}
		sv, _ := services[svc].(map[string]any)
		// The render named every build (images.DoorBuild) and dropped its build: section.
		image, _ := sv["image"].(string)
		if image == "" {
			continue
		}
		run, labels, err := s.startImage(svc, image, config)
		if err != nil {
			return err
		}
		if run != image {
			sv["image"] = run
		}
		details := []string{"image: " + image}
		var unchecked error
		for _, k := range slices.Sorted(maps.Keys(labels)) {
			if s.policy.LabelPasses(k, true) {
				continue
			}
			details = append(details, "label: "+k)
			// devopsy's own and a vet's are never an image's, which no vet reads: only the
			// others are the admin's to let through.
			if unchecked == nil && s.policy.AdminCanLetThrough(k) {
				unchecked = &door.UncheckedLabel{Service: svc, Keys: []string{k}}
			}
		}
		if len(details) > 1 {
			return report.Refused(imageLabelsRefused{&report.Failure{
				Msg:      "service " + svc + ": its image sets a label this server does not take",
				Details:  append(details, "it comes from the image itself (a LABEL in its Dockerfile, or its base image's), not from the compose file"),
				Remedies: []report.Remedy{report.Fix("remove the LABEL and build the image again, or use an image without it")},
			}, unchecked})
		}
	}
	return nil
}

// imageLabelsRefused is checkImageLabels' refusal of an image's own labels, said as its Failure,
// with the first label the server neither checks nor lets through, when one is
// (door.UncheckedLabel), for refusedLabels.
type imageLabelsRefused struct {
	*report.Failure
	unchecked error
}

func (r imageLabelsRefused) Unwrap() []error {
	if r.unchecked == nil {
		return []error{r.Failure}
	}
	return []error{r.Failure, r.unchecked}
}

// refusedLabels refuses with err through the side's logger (doorRefusedOn), by its kind
// (exitOf), then, when a refusal among why is of a label the server neither checks nor lets
// through (door.UncheckedLabel), says the admin's code for the project user to pass on
// (report.LabelUnchecked): the project may remove the label, and only the admin can give it
// a vet (door: vets:) or let it through (door: labels:).
func (s *doorSide) refusedLabels(err error, why ...error) int {
	l := s.logger()
	unchecked := slices.ContainsFunc(why, func(e error) bool {
		var u *door.UncheckedLabel
		return errors.As(e, &u)
	})
	said := ""
	if unchecked {
		said = report.LabelUnchecked.ID
	}
	code := doorRefusedSaying(l, s.exitOf(err), err, said)
	if unchecked {
		l.SayForAdmin(report.ErrorLevel, report.LabelUnchecked)
	}
	return code
}

// startImage is the image svc's start runs, as compose is to name it, and that image's
// labels. Every name moves between this check and compose's create: a name only this
// project writes (a build's, a hold of its own, OwnRef) or devopsy's util image by the
// project's own build or tag in another environment, so it goes by the id read here; any
// other is anyone's on the server (another project's pull of a tag its registry moved, the
// deploy user's build of a registry's name), so it goes pinned, <image>@<digest>
// (images.Pin): an image of this project's (claimed by its id, or named by a hold of its
// own), read where the record of its claims says (door.Policy.ImageRef), by its digest in the
// image's repository, as the devopsy.digest label chooses it, read in one inspect; else
// claimed first, by the digest its claim loaded, a reference by an index's digest included.
// A reference by digest the project has, or an id, is a pin already, one by an index's digest
// read through the record as a plain name is. A plain name its claims' record lacks, or whose
// image is gone, is claimed too, with this project's logins, and one
// still missing refuses the start: compose would pull or build it after this check.
func (s *doorSide) startImage(svc, image, config string) (string, map[string]string, error) {
	missing := report.Refused(fmt.Errorf("refused: %s: its image %s is not here: build or pull it first", svc, image))
	read, own := s.policy.ImageRef(image, doorKnown())
	if own {
		img, err := s.inspectImage(image)
		if errors.Is(err, images.ErrNoImage) || err == nil && img.ID == "" {
			return "", nil, missing
		}
		if err != nil {
			return "", nil, fmt.Errorf("%s: %w", svc, err)
		}
		return img.ID, img.Labels, nil
	}
	var img images.Image
	owned := false
	if read != "" {
		var err error
		img, err = s.inspectImage(read)
		owned = err == nil && s.policy.OwnsImageOf(img.ID, img.Tags)
	}
	// A reference by digest, or an id, read as it is: a pin already.
	pinned := read == image
	digest := ""
	if owned && !pinned {
		digest = images.DigestIn(img, image)
	}
	if !owned || !pinned && digest == "" {
		var err error
		if digest, img, err = s.claim(image, config); err != nil {
			return "", nil, fmt.Errorf("%s: %w", svc, err)
		}
	}
	// A pin by an index's digest goes by the entry the claim checked and loaded for the
	// daemon's platform, as its claim or the record of it says: no image here goes by the
	// index's.
	if digest != "" {
		image, _, _ = strings.Cut(image, "@")
	}
	return images.Pin(image, digest), img.Labels, nil
}

// regrant gives this project user back rwX in entries a root container wrote, where
// the copy took it: an import's tar and a sync's rsync set each item's mode, which on a
// file with an ACL sets its mask, and the mask narrows the project user's entry. As root,
// since an entry's files are its container user's once its owners are given, and only an
// owner or root changes an ACL. Only what lost its group class's write is touched.
func (s *doorSide) regrant(entries []string) error {
	if len(entries) == 0 {
		return nil
	}
	if s.policy.UID == "" {
		return errors.New("no project user to give " + strings.Join(entries, ", ") + " back to")
	}
	if err := ensureUtilImageWith(context.Background(), s.real); err != nil {
		return err
	}
	args := slices.Concat([]string{"run", "--rm", "--network", "none"}, door.RootUtil())
	var targets []string
	for i, e := range entries {
		t := fmt.Sprintf("/e/%d", i)
		args, targets = append(args, "-v", e+":"+t), append(targets, t)
	}
	args = append(append(append(args, remote.UtilImage, "find"), targets...),
		"-xdev", "(", "-type", "d", "-o", "-type", "f", ")", "!", "-perm", "-g=w", "-exec", "setfacl", "-m", "u:"+s.policy.UID+":rwX", "{}", "+")
	c := s.docker(args...)
	c.Stderr = doorErrs()
	if err := c.Run(); err != nil {
		return fmt.Errorf("what %s may write in its entries could not be given back: %w", s.policy.User, err)
	}
	return nil
}

// writtenEntries are the entries of this project's that containers write, by their
// mounts: a detached copy's, given back once it is removed.
func (s *doorSide) writtenEntries(containers []string) []string {
	var entries []string
	for _, c := range containers {
		out, err := s.docker("inspect", "--type", "container", "-f", `{{range .Mounts}}{{if .RW}}{{println .Source}}{{end}}{{end}}`, c).Output()
		if err != nil {
			continue
		}
		for _, src := range strings.Fields(string(out)) {
			if _, entry, ok := s.policy.MntPath(src); ok && entry != "" {
				entries = append(entries, src)
			}
		}
	}
	return entries
}
