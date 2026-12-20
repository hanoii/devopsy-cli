package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/pathlock"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// imagesFlag is the hidden flag release scripts run on a server, under
// the server's image lock, for a release's images (internal/images):
//
//	devopsy --images --name <compose name> [--address <target>]
//	  [--accept <services>] [--again <args>] [--fetched] <action> ...
//
// Its settings are the server's own (serverImages): the scripts pass
// only the environment's name and the address for hints (--again: what
// the operator ran, for a refusal's fix, when not the check's own
// --release or --sync). mode <release>
// (its record's mode, for the script's fetch), check <release> (its data
// services against their data's history, before anything is built or
// pulled: exit 1 when refused), data <environment> <release> (the
// parent's data's windows, for a sync), sync-check <release> and
// sync-done <environment> <release> (the child's side of a sync, the
// parent's in images.SyncImagesEnv), record <release> [<release it
// replaces>] (exit 1 when it cannot), restore [--restart | --restore]
// <release> <release it replaces> [--fetched] [--as-built] (exit
// remote.ImagesRebuildExit when an own image must be built again, which
// the script fetches and tries again, 1 when refused or it cannot; a
// rollback's checks its data services first; --restart, the restart
// after a failed run step: none refused, --accept-image ignored;
// --restore, a full restore: nothing checked; as built, the restart's
// last try, neither exit; each derives its holds, images.Set.holdsFor),
// hold <release> <failed release> (the restart's last resort once
// get_images failed: the holds derived and written into the release's
// listing and compose file without the image lock or Docker, exit 1 when
// one cannot be), ran <environment> <release> [cut] (the history of what
// ran on the data; cut: of an activation cut off past its switch),
// remove <release>... (exit 1 when Docker failed: keep the
// release), fetch-file <release> (the fetch's own compose file, before a
// build-mode fetch), undo [--rollback] <release>, recover <environment>,
// prune; for an environment's
// releases (images.ToPrune, RollbackTarget, RemoveReleases): to-prune
// <environment> <keep> (the ids, one per line), rollback-target
// <environment> (exit 1 without one, said, or when the rule refuses it,
// checked leniently: its config unreadable refuses nothing), remove-releases [--quiet]
// [--gone-ok] <environment> <id>... (exit 1 when refused or a release
// stays).
const imagesFlag = "--images"

// serverImages is the images.Set of the environment a server's devopsy
// runs in, for everything on a server that reads or changes the
// server's images (--images, --export, --import, --snapshot-step, a
// settle): one constructor, from what the server knows of itself and
// nothing a script passes (RecordModeFeature). Its compose name is
// name (a script's --name, else the release's own, composeName); its
// directory is what every script exports (images.BaseEnv), else cwd's
// parent (a command in its current); where its snapshots go is
// snapshotsOf; and its project's record of the names removals could
// not take (images.LeftFile) sits in the project's directory under the
// release root, the server's own setting (remote.ReleaseSettings), which
// every environment of the project shares (remote's leftPath, for the
// listing). No mode: each release's own record says its (images.ModeOf).
// The image lock is in imagesDir.
func serverImages(cwd, name string, out io.Writer) (*images.Set, error) {
	root, err := imagesRoot()
	if err != nil {
		return nil, err
	}
	base := cmp.Or(os.Getenv(images.BaseEnv), filepath.Dir(cwd))
	project, err := projectUnder(root, base)
	if err != nil {
		return nil, err
	}
	// A project user's builds are named by the door (images.DoorBuild), and listed so.
	door := behindDoor()
	list := func(rel string) ([]images.Service, error) { return images.ListCompose(rel, door, errOut) }
	listAll := func(rel string) ([]images.Service, error) { return images.ListComposeAll(rel, door, errOut) }
	return &images.Set{Docker: images.CLI{Door: behindDoor()}, Name: name, Out: out, List: list, ListAll: listAll, Door: door, Copied: copiedServices,
		Left: filepath.Join(root, project, images.LeftFile), Base: base, Snapshots: snapshotsOf(base)}, nil
}

// projectImages is a Set of the project at dir's record of names left (images.LeftFile) alone,
// none for an empty dir: no environment's, so it reads nothing of a release, which its retry
// (Set.Retry) and the dangling prune need none of. For --gc, over every project.
func projectImages(dir string, out io.Writer) *images.Set {
	left := ""
	if dir != "" {
		left = filepath.Join(dir, images.LeftFile)
	}
	return &images.Set{Docker: images.CLI{Door: behindDoor()}, Left: left, Out: out}
}

// copiedServices are the services a copy of rel writes (images.Set.Copied),
// or with all a take: by the labels and what is there, as syncData and a
// take go, the links in a bind source resolved as they do.
func copiedServices(rel string, all bool) ([]string, error) {
	projectDir, services, err := cli.SyncServices(filepath.Join(rel, remote.CodeDir), os.Environ())
	if err != nil {
		return nil, err
	}
	var names []string
	for _, s := range services {
		if !(all && s.HasData) && s.Copy != cli.CopyVolumes {
			continue
		}
		there := false
		for _, e := range s.Dirs {
			if _, err := os.Stat(filepath.Join(projectDir, "mnt", e)); err == nil {
				there = true
			}
		}
		for _, v := range s.Volumes {
			// One Docker cannot tell of counts: a window too many is judged,
			// one too few lets data land unjudged.
			if ok, err := volumeExists(context.Background(), v.Name); ok || err != nil {
				there = true
			}
		}
		if there {
			names = append(names, s.Name)
		}
	}
	return names, nil
}

// imagesRoot is the server's release root, under which its image lock
// and every project's record sit (remote.ReleaseSettings, as the
// scripts' prelude reads it).
func imagesRoot() (string, error) {
	r, err := remote.ReleaseSettings()
	if err != nil {
		return "", fmt.Errorf("the server's release settings: %w", err)
	}
	return r.Root, nil
}

// imagesDir is where this user's image lock and its holders are (remote.ImagesLock): a project
// user's home, behind the door, else the release root (imagesRoot). A project user's release root
// under releases: root is the deploy user's directory, where it can create nothing, and its home
// is its own in every layout, the default one's root included.
func imagesDir() (string, error) {
	if behindDoor() {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("this user's home, where its image lock is: %w", err)
		}
		return home, nil
	}
	return imagesRoot()
}

// projectUnder is the project whose directory base is in, under root
// (<root>/<project>/[<instance>/]<environment>): the first part of the
// path from one to the other, resolved both when base is written
// otherwise than root (the release root through a link).
func projectUnder(root, base string) (string, error) {
	rel, err := filepath.Rel(root, base)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		r, rerr := filepath.EvalSymlinks(root)
		b, berr := filepath.EvalSymlinks(base)
		if rerr == nil && berr == nil {
			rel, err = filepath.Rel(r, b)
		}
	}
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("%s is not an environment under the release root %s", base, root)
	}
	return strings.SplitN(filepath.ToSlash(rel), "/", 2)[0], nil
}

func runImages(args []string) int {
	// Short steps that change what releases run, under the image lock:
	// they finish whatever happens to the session. Go would die of a
	// SIGPIPE writing to a gone one, and of a SIGTERM, even ignored by
	// the script (it only keeps an inherited SIGINT and SIGHUP ignored).
	signal.Ignore(syscall.SIGPIPE, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	rollback, named, quiet, goneOK, fetched, asBuilt, restart, fullRestore := false, false, false, false, false, false, false, false
	var name, address, again string
	var accept map[string]bool
	var words []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--fetched":
			fetched = true
		case "--as-built":
			// The restart's last try: bookmarks back whatever the build
			// keys say (images.Set.AsBuilt).
			asBuilt = true
		case "--restart":
			restart = true
		case "--restore":
			fullRestore = true
		case "--name", "--address", "--accept", "--again":
			if i+1 == len(args) {
				return usage(nil, cli.UsageError{Flag: imagesFlag + " " + args[i], Needs: "a value", Usage: imagesWords})
			}
			switch args[i] {
			case "--name":
				name, named = args[i+1], true
			case "--address":
				address = args[i+1]
			case "--again":
				// What the operator ran, for a refusal's fix
				// (images.Set.Again).
				again = args[i+1]
			case "--accept":
				// The services --accept-image named (remote.ImagesAcceptEnv).
				accept = map[string]bool{}
				for _, svc := range strings.FieldsFunc(args[i+1], func(r rune) bool { return r == ',' || r == ' ' }) {
					accept[svc] = true
				}
			}
			i++
		case "--rollback":
			rollback = true
		case "--quiet":
			quiet = true
		case "--gone-ok":
			goneOK = true
		default:
			words = append(words, args[i])
		}
	}
	// The name decides the bookmarks: one forgotten would make
	// devopsy-<id> ones every environment shares.
	if !named {
		return usage(nil, cli.UsageError{Flag: imagesFlag, Needs: "--name <compose name>", Usage: imagesWords})
	}
	if len(words) == 0 {
		return usage(nil, cli.UsageError{Flag: imagesFlag, Needs: "an action", Usage: imagesWords})
	}
	cwd, err := os.Getwd()
	if err != nil {
		report.Fail(err)
		return 1
	}
	s, err := serverImages(cwd, name, errOut)
	if err != nil {
		report.Fail(err)
		return 1
	}
	s.Address, s.Accept, s.AsBuilt, s.Restart, s.NoCheck, s.Again = address, accept, asBuilt, restart, fullRestore, again
	// A reset's wipe starts every history over (images.Set.Reset).
	s.Reset = os.Getenv(remote.SyncResetEnv) != ""
	if restart {
		// The release accepted its new image, never the old one back on
		// the new data: the restart holds what the rule refuses.
		s.Accept = nil
	}
	if v := os.Getenv(images.SyncImagesEnv); v != "" {
		data, err := images.DecodeData(v)
		if err != nil {
			report.Fail(fmt.Errorf("the parent's images (%s): %w", images.SyncImagesEnv, err))
			return 1
		}
		s.SyncData = data
	}
	rest := words[1:]
	arg := func(i int) string {
		if i < len(rest) {
			return rest[i]
		}
		return ""
	}
	switch words[0] {
	case "mode":
		// The release's own mode, for the script's fetch (fetchImages).
		if len(rest) != 1 {
			return imagesUsage(words, "<release>")
		}
		fmt.Println(images.ModeOf(rest[0]))
	case "check":
		if len(rest) != 1 {
			return imagesUsage(words, "<release>")
		}
		// A check: a failure exits by its kind, its listing's load's included (kindExit).
		if err := s.Check(rest[0]); errors.Is(err, images.ErrRefused) {
			return checkCode(remote.CheckRefusedExit)
		} else if err != nil {
			return kindExit(loadMarked(err), 1)
		}
	case "record":
		if len(rest) < 1 || len(rest) > 2 {
			return imagesUsage(words, "<release>", "[<release it replaces>]")
		}
		if s.Record(rest[0], arg(1)) != nil {
			return 1
		}
	case "restore":
		if len(rest) != 2 {
			return imagesUsage(words, "<release>", "<release it replaces>")
		}
		// A rollback's check before its switch (img_checked restore): a failure exits by its kind,
		// its listing's load's included, as check's; the restart's reads the rebuild's alone.
		if err := s.Restore(rest[0], rest[1], fetched); errors.Is(err, images.ErrGone) {
			return remote.ImagesRebuildExit
		} else if errors.Is(err, images.ErrRefused) {
			return checkCode(remote.CheckRefusedExit)
		} else if err != nil {
			return kindExit(loadMarked(err), 1)
		}
	case "hold":
		// The restart's last resort, without the image lock or Docker
		// (images.Set.LastHold): exit 1 when a hold could not be written.
		if len(rest) != 2 {
			return imagesUsage(words, "<release>", "<failed release>")
		}
		if s.LastHold(rest[0], rest[1]) != nil {
			return 1
		}
	case "data":
		if len(rest) != 2 {
			return imagesUsage(words, "<environment>", "<release>")
		}
		// Labels that cannot be read refuse the sync, before its copy: a
		// missing window would land as data of no version.
		if _, err := s.ListAll(rest[1]); err != nil {
			report.Fail(fmt.Errorf("could not read the labels of %s: %w", filepath.Base(rest[1]), err))
			return 1
		}
		data, err := s.ParentData(rest[0], rest[1])
		if err != nil {
			report.Fail(err)
			return 1
		}
		fmt.Print(data)
	case "sync-check":
		if len(rest) != 1 {
			return imagesUsage(words, "<release>")
		}
		// A holder's check (img_checked sync-check): its refusal is the check's, a holder's
		// refused, any other failure exits by its kind, as check's.
		if err := s.CheckLanding(rest[0], s.SyncLanding(s.SyncData, "")); errors.Is(err, images.ErrRefused) {
			return checkCode(remote.CheckRefusedExit)
		} else if err != nil {
			return kindExit(loadMarked(err), 1)
		}
	case "sync-done":
		if len(rest) != 2 {
			return imagesUsage(words, "<environment>", "<release>")
		}
		// What failed, on one line on stdout, for the holder's words and
		// the mark's (images.Land).
		if err := s.Land(rest[0], rest[1], s.SyncLanding(s.SyncData, os.Getenv(remote.SyncFromTargetEnv))); err != nil {
			fmt.Println(strings.Join(strings.Fields(err.Error()), " "))
			return 1
		}
	case "ran":
		// cut: on a release whose activation was cut off past its switch.
		if len(rest) < 2 || len(rest) > 3 || (len(rest) == 3 && rest[2] != "cut") {
			return imagesUsage(words, "<environment>", "<release>", "[cut]")
		}
		ran := s.Ran
		if len(rest) == 3 {
			ran = s.RanCut
		}
		if ran(rest[0], rest[1]) != nil {
			return 1
		}
	case "fetch-file":
		if len(rest) != 1 {
			return imagesUsage(words, "<release>")
		}
		builds, err := s.WriteFetch(rest[0])
		if err != nil {
			report.Fail(fmt.Errorf("could not write the fetch's compose file: %w", err))
			return 1
		}
		// The script builds only what there is to build (fetchImages).
		if builds {
			fmt.Println(images.FetchBuilds)
		}
	case "undo":
		if len(rest) != 1 {
			return imagesUsage(words, "<release>")
		}
		s.Undo(rest[0], rollback)
	case "recover":
		if len(rest) != 1 {
			return imagesUsage(words, "<environment>")
		}
		for _, id := range s.Recover(rest[0]) {
			goNote(rest[0], activity.KindFetchRecovered, func(l *activity.Line) { l.Release = id; scriptPid(l) })
		}
	case "remove":
		// Docker failing midway: the release stays (exit 1), so the next
		// removal finds its listing again.
		code := 0
		rm := s.Removal()
		for _, r := range rest {
			if err := rm.Remove(r); err != nil {
				s.SayRemoveFailed(filepath.Base(r), err)
				code = 1
			}
		}
		rm.Done()
		return code
	case "prune":
		s.Prune()
	case "to-prune":
		k, err := strconv.Atoi(arg(1))
		if len(rest) != 2 || err != nil {
			return imagesUsage(words, "<environment>", "<keep>")
		}
		for _, id := range images.ToPrune(rest[0], k) {
			fmt.Println(id)
		}
	case "rollback-target":
		if len(rest) != 1 {
			return imagesUsage(words, "<environment>")
		}
		id := images.RollbackTarget(rest[0])
		if id == "" {
			// Just rolled back, the newer release is there: going forward is a release.
			if above := images.RolledBackAbove(rest[0]); above != "" {
				report.Say(report.ErrorLevel, "no release before the current one", []string{above + ", the newer one, was rolled back, and a rollback never goes to it again"},
					report.Offer(report.Hint, "to go forward, release again:", remote.SessionFrom(os.Getenv).Releasing("--release")))
				return checkCode(remote.CheckRefusedExit)
			}
			report.Error("no release before the current one")
			return checkCode(remote.CheckRefusedExit)
		}
		if errors.Is(s.CheckRollback(filepath.Join(rest[0], "releases", id)), images.ErrRefused) {
			return checkCode(remote.CheckRefusedExit)
		}
		fmt.Println(id)
	case "remove-releases":
		if len(rest) < 2 {
			return imagesUsage(words, "<environment>", "<id>...")
		}
		// A removal of releases' record (its script's, scriptOp) holds the ids as each goes, so
		// its end names what went whoever writes it; a pruning notes each as it goes, so one cut
		// midway leaves the notes of what went.
		var went []string
		record := scriptRecord(rest[0], activity.KindReleasesRemove)
		err := s.RemoveReleases(rest[0], rest[1:], quiet, goneOK, func(id string) {
			went = append(went, id)
			if quiet {
				goNote(rest[0], activity.KindPruned, func(l *activity.Line) { l.SetChanged([]string{id}); scriptPid(l) })
			}
			if record != "" {
				updateRecord(record, func(l *activity.Line) { l.SetChanged(went) })
			}
		})
		if errors.Is(err, images.ErrRefused) {
			return checkCode(remote.CheckRefusedExit)
		}
		if err != nil {
			return 1
		}
	default:
		return imagesUsage(words)
	}
	return 0
}

// imagesWords is --images' usage: every action it takes.
const imagesWords = imagesFlag + " --name <compose name> mode|check|fetch-file|record|restore|hold|ran|data|sync-check|sync-done|undo|recover|remove|prune|to-prune|rollback-target|remove-releases ..."

// imagesUsage is the usage error of --images given words, its action and what follows it,
// where the action takes the words names (wordsError), any action with none.
func imagesUsage(words []string, names ...string) int {
	u := cli.UsageError{Flag: imagesFlag, Word: words[0]}
	if len(names) > 0 {
		u = cli.WordsError(imagesFlag, words, append(words[:1:1], names...)...)
	}
	u.Usage = imagesWords
	return usage(nil, u)
}

// imagesShared takes the server's image lock shared (imagesLock),
// as a sync's img sync-check and sync-done do, for an import's check and
// take-over of the export's history of its data, and a restore's pulls
// and bookmarks: a removal elsewhere, which takes it exclusively, then
// never runs between them. Waits up to 10 minutes, saying so (boundedWait).
func imagesShared(ctx context.Context) (unlock func(), err error) {
	root, err := imagesDir()
	if err != nil {
		return nil, err
	}
	return imagesLock{root: root, how: syscall.LOCK_SH}.take(ctx, report.Default())
}

// imagesLock is a take of the server's image lock in root (remote.ImagesLock), shared or
// exclusive (how, syscall.LOCK_SH or LOCK_EX), as the scripts' image_lock takes it: waited for
// up to bound (waitBound when zero) and said (boundedWait), or never waited for (now:
// errImagesBusy when held); its holder written as who doing what when who is set
// (imagesLockAt), which a waiter's message reads. Exclusive, it holds only while Docker answers
// (docker, "docker" when empty, its version): a removal goes by Docker's answers, and with none
// every image would look gone.
type imagesLock struct {
	root       string
	how        int
	bound      time.Duration
	now        bool
	who, doing string
	docker     string
}

// errImagesBusy is a take that never waits (imagesLock.now) finding the lock held.
var errImagesBusy = errors.New("the server's images are in use")

// take takes l, saying its wait through log, the door's output held while it is held (lockHold:
// a claim's, which the deploy user's removals wait for), unlock letting both go.
func (l imagesLock) take(ctx context.Context, log *report.Logger) (unlock func(), err error) {
	h := holdOn(log)
	try := func() (bool, error) {
		u, ok, err := imagesLockAt(l.root, l.how, l.who, l.doing)
		unlock = u
		return ok, err
	}
	if l.now {
		ok, err := try()
		switch {
		case err != nil:
			return nil, err
		case !ok:
			return nil, errImagesBusy
		}
		h.taken()
	} else if err := h.wait(ctx, boundedWait{what: "the server's images", heldBy: func() string { return imageHolders(l.root, time.Now()) }, lock: activity.LockImages, bound: l.bound}, log, try); err != nil {
		return nil, err
	}
	locked := unlock
	unlock = func() {
		locked()
		h.let()
	}
	if l.how == syscall.LOCK_EX && exec.CommandContext(ctx, cmp.Or(l.docker, "docker"), "version").Run() != nil {
		unlock()
		return nil, errors.New("Docker is not answering")
	}
	return unlock, nil
}

// imageHolders is who holds the server's image lock in root, as the scripts' image_holders says
// it, its wait's held words in either: each live holder's file in remote.ImagesHolders
// (remote.HolderLine) as "<who> (<what>, <time held>)", joined, else "another release".
func imageHolders(root string, now time.Time) string {
	entries, _ := os.ReadDir(filepath.Join(root, remote.ImagesHolders))
	var held []string
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || !e.Type().IsRegular() || syscall.Kill(pid, 0) == syscall.ESRCH {
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, remote.ImagesHolders, e.Name()))
		f := strings.SplitN(strings.TrimSuffix(string(data), "\n"), " ", 3)
		since, serr := strconv.ParseInt(f[0], 10, 64)
		if err != nil || len(f) < 3 || serr != nil {
			continue
		}
		s := max(int64(0), now.Unix()-since)
		t := fmt.Sprintf("%ds", s)
		if s >= 60 {
			t = fmt.Sprintf("%dm%ds", s/60, s%60)
		}
		held = append(held, f[1]+" ("+f[2]+", "+t+")")
	}
	if len(held) == 0 {
		return "another release"
	}
	return strings.Join(held, ", ")
}

// imagesLockAt takes the server's image lock in root (remote.ImagesLock) shared or
// exclusively (how) when it is free at once: ok false when busy. While it holds the
// lock, a holder named who writes remote.ImagesHolders/<pid> as the scripts' image_lock does
// (remote.HolderLine), which a waiter's message reads: for messages only, so a write that
// fails fails nothing.
func imagesLockAt(root string, how int, who, doing string) (unlock func(), ok bool, err error) {
	// This user's alone, one made open before closed: flock takes any descriptor, a read-only
	// one too, and another user's exclusive holder would hold every removal on the server. A
	// chmod that fails goes on, as the scripts' image_lock does, the lock being open already.
	f, err := os.OpenFile(filepath.Join(root, remote.ImagesLock), os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return nil, false, fmt.Errorf("the server's image lock: %w", err)
	}
	_ = f.Chmod(0o600)
	if ok, err := tryFlock(f, how); !ok {
		f.Close()
		if err != nil {
			return nil, false, fmt.Errorf("the server's image lock: %w", err)
		}
		return nil, false, nil
	}
	holder := ""
	if who != "" {
		holder = filepath.Join(root, remote.ImagesHolders, strconv.Itoa(os.Getpid()))
		if os.MkdirAll(filepath.Dir(holder), 0o700) == nil {
			_ = os.Chmod(filepath.Dir(holder), 0o700)
			_ = os.WriteFile(holder, []byte(remote.HolderLine(time.Now(), who, doing)), 0o600)
		}
	}
	return func() {
		if holder != "" {
			os.Remove(holder)
		}
		pathlock.Release(f)
	}, true, nil
}
