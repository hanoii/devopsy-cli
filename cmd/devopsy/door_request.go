package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// The door's requests (--door): each one's run, the claims, the streams, and what refuses a
// foreign container.

// request answers a Docker command other than compose.
func (s *doorSide) request(config string, argv []string) int {
	s.sweepWork()
	a, err := door.Decide(argv, s.policy, s, s, doorKnown())
	// Whatever refuses leaves none of the work directories it made (copies, logins).
	refused := func(err error) int {
		for _, d := range s.made {
			s.removeWork(d)
		}
		return s.refused(err)
	}
	if err != nil {
		return refused(err)
	}
	// Its line, right after it was allowed and before anything of it changes: a request that
	// only reads writes none, one of no class one all the same.
	if !activity.DoorClassReads(a.Class) {
		l := s.writer.line(activity.KindDoorRequest)
		l.What = cmp.Or(a.Class, "unknown")
		l.Env = s.writer.envOf(s.envOfAction(a))
		if err := s.factFirst(l); err != nil {
			return refused(err)
		}
	}
	for _, e := range a.Entries {
		if err := s.closedDir(filepath.Dir(e.Path), "rX"); err != nil {
			return refused(err)
		}
		if err := s.makeEntry(e.Path, e.File); err != nil {
			return refused(err)
		}
	}
	// A removal that fails fails the request: what asked for it (a release's removal, a
	// clone's) resumes it, and goes on only from one that went.
	var kept []string
	for _, path := range a.Remove {
		if s.read("remove", path).Run() != nil {
			kept = append(kept, path)
		}
	}
	if len(kept) > 0 {
		report.Error("could not remove " + strings.Join(kept, ", "))
		return 1
	}
	for _, ref := range a.Claims {
		digest, _, err := s.claim(ref, config)
		if err != nil {
			return refused(err)
		}
		// What Docker then runs names the image the claim got, by its digest: the name is
		// anyone's to move right after the pull (a tag's source would take the mover's). A
		// format's value is no image.
		for i := 1; i < len(a.Docker); i++ {
			if a.Docker[i] == ref && a.Docker[i-1] != "--format" && a.Docker[i-1] != "-f" {
				a.Docker[i] = images.ByDigest(ref, digest)
			}
		}
	}
	if a.Stream != nil || len(a.Docker) > 0 {
		if err := s.stillAsked(); err != nil {
			return refused(fmt.Errorf("refused: %w", err))
		}
	}
	if a.Stream != nil {
		return s.stream(a.Stream)
	}
	if a.DropClaimHolds {
		s.dropClaimHolds()
	}
	if len(a.Docker) == 0 {
		os.Stdout.WriteString(a.Output)
		_, _ = io.WriteString(report.Default().Writer(), a.Said)
		return a.Exit
	}
	env := s.env
	if a.Docker[0] == "build" {
		env = s.networkEnv()
	}
	stdin := io.Reader(os.Stdin)
	if a.Stdin != "" {
		stdin = strings.NewReader(a.Stdin)
	}
	regrant := slices.Concat(a.Regrant, s.writtenEntries(a.Removes))
	if a.Stdin == "" && len(a.Collect) == 0 && len(a.Cleanup) == 0 && len(regrant) == 0 && a.Unclaim == "" {
		err := execDecided(s.real, append([]string{"docker"}, a.Docker...), env)
		return refused(err)
	}
	c := exec.Command(s.real, a.Docker...)
	c.Env = env
	c.Stdin, c.Stdout, c.Stderr = stdin, os.Stdout, doorErrs()
	code := 0
	if err := c.Run(); err != nil {
		code = 1
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		}
	}
	// A copy cut halfway narrowed what it wrote too.
	if err := s.regrant(regrant); err != nil {
		report.SayErr(report.WarnLevel, err)
		if code == 0 {
			code = 1
		}
	}
	for _, co := range a.Collect {
		if code == 0 && s.read("collect", co.Dir, co.Dest).Run() != nil {
			code = 1
		}
		s.removeWork(co.Dir)
	}
	for _, d := range a.Cleanup {
		s.removeWork(d)
	}
	if code == 0 && a.Unclaim != "" {
		s.unclaim(a.Unclaim)
	}
	return code
}

// unclaim removes this project's claim holds (images.ClaimHold) from the image ref names, a
// hold of its own (a release's bookmark) that keeps it from now: a claim's hold only bridges
// the claim to that bookmark. A hold left by a failure here goes with the project's next
// pruning (dropClaimHolds).
func (s *doorSide) unclaim(ref string) {
	img, err := s.inspectImage(ref)
	if err != nil {
		return
	}
	for _, t := range img.Tags {
		if images.OwnClaimHold(t, s.policy.Project) {
			_ = s.docker("image", "rm", t).Run()
		}
	}
}

// dropClaimHolds removes this project's claim holds from every image, the project's pruning
// (its image prune): one a cut claim or a failed unclaim left, or a claim's no bookmark
// followed (an inspect's, a start's). Its releases' bookmarks hold what they run. Nothing here
// fails the pruning, which never fails a release.
func (s *doorSide) dropClaimHolds() {
	out, err := s.docker("image", "ls", "--format", "{{.Repository}}:{{.Tag}}").Output()
	if err != nil {
		return
	}
	for _, t := range strings.Fields(string(out)) {
		if images.OwnClaimHold(t, s.policy.Project) {
			_ = s.docker("image", "rm", t).Run()
		}
	}
}

// stream runs a restore's pipe: the file by the project user's rights, through a
// container with no mounts, into its FIFO by the same rights.
func (s *doorSide) stream(st *door.Stream) int {
	c := s.docker(st.Docker...)
	c.Stderr = doorErrs()
	for _, err := range pipeline(s.read("cat", st.From), c, s.read("write", st.To)) {
		if err != nil {
			return 1
		}
	}
	return 0
}

// containerRows is what says whose each container is, one JSON array per line: a label's
// value is anyone's to write, spaces included.
var containerRows = []string{"ps", "-a", "--no-trunc", "--format",
	`[{{json .ID}},{{json (.Label "com.docker.compose.project")}},{{json (.Label "devopsy.env")}},{{json (.Label "devopsy.door")}},{{json .Names}}]`}

// containerLabels are the server's containers by id, with the labels that say whose they are,
// and each one's name, for what devopsy says of it.
func containerLabels(c *exec.Cmd) (labels map[string]map[string]string, names map[string]string, err error) {
	out, err := c.Output()
	if err != nil {
		return nil, nil, fmt.Errorf("cannot read what runs: %w", err)
	}
	labels, names = map[string]map[string]string{}, map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		var row []string
		if err := json.Unmarshal([]byte(line), &row); err != nil || len(row) != 5 {
			return nil, nil, fmt.Errorf("cannot read what runs: %q", line)
		}
		labels[row[0]] = map[string]string{"com.docker.compose.project": row[1], "devopsy.env": row[2], door.DoorLabel: row[3]}
		names[row[0]] = row[4]
	}
	return labels, names, nil
}

// foreign refuses while a container the door did not make for this user is under the
// project's names (foreignUnder).
func (s *doorSide) foreign() error { return refusal(foreignUnder(s.policy, s.docker)) }

// foreignUnder refuses while containers the door did not make are under p's project's names
// (door.Policy.Foreign), every container read through docker, naming them (foreignError): what
// the deploy user runs there stays out of the door's reach, for the door, add and a destroy.
// A read that fails is an error.
func foreignUnder(p door.Policy, docker func(args ...string) *exec.Cmd) error {
	all, _, err := containerLabels(docker(containerRows...))
	if err != nil {
		return err
	}
	if ids := p.Foreign(all); len(ids) > 0 {
		return foreignError(p.Project, ids, all)
	}
	return nil
}

// dockerCommand is a docker command as the deploy user runs it, for a check that reads Docker
// (foreignUnder) outside the door.
func dockerCommand(args ...string) *exec.Cmd { return exec.Command("docker", args...) }

// refusal is err as the door says it, "refused: " first, a refusal's own words kept.
func refusal(err error) error {
	if err == nil || strings.HasPrefix(err.Error(), "refused: ") {
		return err
	}
	return fmt.Errorf("refused: %w", err)
}

// foreignError names what holds a project's names outside the door, and how it goes: a
// refusal of what is under them (report.Refused), where a read that fails is none.
func foreignError(project string, ids []string, all map[string]map[string]string) error {
	var names []string
	for _, id := range ids {
		name := all[id]["com.docker.compose.project"]
		if name == "" {
			name = all[id]["devopsy.env"]
		}
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	// Every project named goes down, one command each.
	var downs []string
	for _, n := range names {
		downs = append(downs, "docker compose -p "+remote.QuoteWord(n)+" down")
	}
	return report.Refused(&report.Failure{Msg: fmt.Sprintf("refused: containers the door did not make are under %s's names: %s", project, strings.Join(names, ", ")),
		Remedies: []report.Remedy{report.Fix("the deploy user takes them down on the server (in its --shell-host), which keeps their volumes:", downs...)}})
}
