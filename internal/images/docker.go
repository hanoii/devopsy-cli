package images

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// CLI is Docker through its command line, as the server's PATH finds it. Door says that docker
// is the door's client (a project user's, devopsy itself), which alone gets a token for its
// lines (heldRun): Docker's own words are never devopsy's, whatever they start with.
type CLI struct{ Door bool }

func (d CLI) run(args ...string) (string, error) {
	return dockerAnswer(exec.Command("docker", args...), d.Door)
}

// dockerAnswer is what cmd, a docker, printed, what it said on its stderr passed on as it said it
// (report.Logger.Settle), else its failure: ErrNoImage for an image Docker has not, in words no
// devopsy proved, the rest of what it said passed on, else one error of what it said, the door's
// client's error line (door: its lines alone are proven), what it held replayed as it said it
// (report.Said), or Docker's words.
func dockerAnswer(cmd *exec.Cmd, door bool) (string, error) {
	var out bytes.Buffer
	cmd.Stdout = &out
	h, err := heldRun(cmd, door)
	if _, other := h.Lines(); err != nil && slices.ContainsFunc(other, NoSuchImage) {
		// An answer its caller acts on: Docker's own line is that answer, the rest goes on.
		_ = report.Default().Settle(h.Without(NoSuchImage), nil, nil)
		return "", ErrNoImage
	}
	err = report.Default().Settle(h, err, func(words string, err error) error {
		if words == "" {
			return err
		}
		return errors.New(words)
	})
	if err != nil {
		return "", err
	}
	return out.String(), nil
}

// NoSuchImage says whether line, words no devopsy proved, is Docker's for an image it has not.
func NoSuchImage(line string) bool { return strings.Contains(line, "No such image") }

// heldRun runs cmd with its stderr held, read apart by a token of its own when prove (a devopsy
// it starts, never Docker: report.Holding): what it said comes back in order, its own lines the
// ones it proved, never ones that only start like them. Its caller passes them on, proven again
// with the session's (report.Held.PassOn, report.Said).
func heldRun(cmd *exec.Cmd, prove bool) (*report.Held, error) {
	env := cmd.Env
	if env == nil {
		env = os.Environ()
	}
	var r *report.ProofReader
	var h *report.Held
	cmd.Env, r, h = report.Holding(env, prove)
	cmd.Stderr = r
	err := cmd.Run()
	r.Flush()
	return h, err
}

func (d CLI) ID(ref string) (string, error) {
	out, err := d.run("image", "inspect", "--format", "{{.Id}}", ref)
	return strings.TrimSpace(out), err
}

func (d CLI) RepoTags(repo string) ([]string, error) {
	out, err := d.run("image", "ls", "--format", "{{.Repository}}:{{.Tag}}", repo)
	return strings.Fields(out), err
}

func (d CLI) Tag(src, dst string) error {
	_, err := d.run("tag", src, dst)
	return err
}

func (d CLI) Remove(ref string) error {
	_, err := d.run("image", "rm", ref)
	return err
}

func (d CLI) Users(id string) ([]string, error) {
	// The container's id first: a container outside Compose has an empty
	// label, which alone would read as no container at all.
	out, err := d.run("ps", "-a", "--filter", "ancestor="+id, "--format", `{{.ID}} {{.Label "com.docker.compose.project"}}`)
	if err != nil {
		return nil, err
	}
	var us []string
	for _, line := range strings.Split(out, "\n") {
		if c, project, ok := strings.Cut(line, " "); ok && c != "" {
			us = append(us, strings.TrimSpace(project))
		}
	}
	return us, nil
}

func (d CLI) Prune() (string, error) {
	out, err := d.run("image", "prune", "-f")
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(line, "Total reclaimed space: "); ok {
			return strings.TrimSpace(v), err
		}
	}
	return "", err
}

func (d CLI) Inspect(ref string) (Image, error) {
	out, err := d.run("image", "inspect", "--format", InspectFormat, ref)
	if err != nil {
		return Image{}, err
	}
	img, err := ParseImage([]byte(out))
	if err != nil {
		return Image{}, fmt.Errorf("docker image inspect %s: %w", ref, err)
	}
	return img, nil
}

// InspectFormat is docker image inspect's format ParseImage reads.
const InspectFormat = "{{json .}}"

// ParseImage reads one image as docker image inspect prints it in
// InspectFormat: the one reader, devopsy's and the door's.
func ParseImage(out []byte) (Image, error) {
	var v struct {
		ID          string `json:"Id"`
		RepoTags    []string
		RepoDigests []string
		Created     string
		Size        int64
		Config      struct{ Labels map[string]string }
	}
	if err := json.Unmarshal(bytes.TrimSpace(out), &v); err != nil {
		return Image{}, err
	}
	created, _ := time.Parse(time.RFC3339Nano, v.Created)
	return Image{ID: v.ID, Digests: v.RepoDigests, Tags: v.RepoTags, Labels: v.Config.Labels, Created: created, Version: v.Config.Labels[VersionLabel], Size: v.Size}, nil
}

func (d CLI) Pull(ref string) error {
	_, err := d.run("pull", "-q", ref)
	return err
}

func (d CLI) Containers(project string) ([]Container, error) {
	ids, err := d.run("ps", "-a", "-q", "--no-trunc", "--filter", "label=com.docker.compose.project="+project)
	if err != nil || strings.TrimSpace(ids) == "" {
		return nil, err
	}
	out, err := d.run(append([]string{"inspect", "--format", "{{json .}}"}, strings.Fields(ids)...)...)
	if err != nil {
		return nil, err
	}
	var cs []Container
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var v struct {
			Name  string
			Image string
			State struct {
				Status    string
				StartedAt time.Time
			}
			Config struct {
				Image  string
				Labels map[string]string
			}
		}
		if err := json.Unmarshal([]byte(line), &v); err != nil {
			return nil, fmt.Errorf("docker inspect: %w", err)
		}
		l := v.Config.Labels
		cs = append(cs, Container{Name: strings.TrimPrefix(v.Name, "/"), Service: l["com.docker.compose.service"], Image: v.Image, Ref: v.Config.Image, State: v.State.Status, Started: v.State.StartedAt, OneOff: l["com.docker.compose.oneoff"] == "True", Digest: l[DigestLabel]})
	}
	return cs, nil
}

// VersionLabel is the OCI label some images carry with their version:
// shown, never compared.
const VersionLabel = "org.opencontainers.image.version"

// NoReleaseComposeEnv set keeps devopsy's own compose file
// (ComposeFile) out of a project's files: a listing reads
// the project's choices alone, never the holds an earlier activation
// wrote.
const NoReleaseComposeEnv = "DEVOPSY_INTERNAL_NO_RELEASE_COMPOSE"

// LoadKindEnv names the descriptor, the write end of a pipe the listing hands it, on which the
// listing's devopsy writes, when its load of the project fails, the code of that failure's kind
// (the door's codes for its kinds, cmd/devopsy's kindExits): a descriptor, never its exit, which
// is compose's own once the load passed, any code at all, and never a file, which a signal's end
// would leave behind and the project's code, run by the load, could find and write.
const LoadKindEnv = "DEVOPSY_INTERNAL_LOAD_KIND"

// loadKindFD is the descriptor the listing's devopsy gets the pipe's write end on (LoadKindEnv),
// its first of cmd.ExtraFiles.
const loadKindFD = 3

// LoadFailed is a listing whose devopsy's load of the project failed, Code that failure's kind
// as it wrote it (LoadKindEnv), so a check exits by the kind as for its own load's (the code read
// back as the kind's mark on the check's side).
type LoadFailed struct {
	Code int
	Err  error
}

func (e *LoadFailed) Error() string { return e.Err.Error() }
func (e *LoadFailed) Unwrap() error { return e.Err }

// ListCompose lists the services a release runs: compose config in its
// code, through the server's devopsy (its environment loaded, like any
// command there), with the release script's variables, without devopsy's
// own file and without profiles. door says the listing is a project
// user's, behind the door, whose builds the door names (DoorBuild).
//
// Behind the door, in a release that builds, a sharer of a build is named
// from every profile's services, as the door's render reads them: the
// listing reads every profile's config first, which is the listing itself
// when no service is under a profile (both configs are then the same), and
// otherwise keeps of it the services the plain config has (activeOf), so
// which are active is compose's own reading.
// said is where the listing's own lines go on, devopsy's own writer (listCompose).
func ListCompose(rel string, door bool, said report.Prover) ([]Service, error) {
	config := func(args []string) ([]Service, error) { return listCompose(rel, door, said, args...) }
	if !doorBuildsIn(rel, door) {
		return config(plainConfig)
	}
	return listDoorBuilds(config)
}

// listDoorBuilds is ListCompose behind the door in a release that builds, config one compose
// config of its (plainConfig or everyProfileConfig): every profile's first, and the plain one
// too only when a service is under a profile, joined (activeOf).
func listDoorBuilds(config func(args []string) ([]Service, error)) ([]Service, error) {
	all, err := config(everyProfileConfig)
	if err != nil || !slices.ContainsFunc(all, func(s Service) bool { return s.Profiled }) {
		return all, err
	}
	plain, err := config(plainConfig)
	if err != nil {
		return nil, err
	}
	return activeOf(all, plain)
}

// ListComposeAll is ListCompose of every profile's services: the labels of
// what a copy, a take and an export write (parentData).
func ListComposeAll(rel string, door bool, said report.Prover) ([]Service, error) {
	return listCompose(rel, door, said, everyProfileConfig...)
}

var (
	plainConfig        = []string{"--", "config", "--format", "json"}
	everyProfileConfig = []string{"--", "--profile", "*", "config", "--format", "json"}
)

// activeOf is all, every profile's services, kept to those of plain, the
// active ones: each named as every profile's listing names it (a sharer
// by its builder's build). A sharer kept whose builder is not refuses
// (SharedUnbuilt): the release builds no such build, and the name the
// door gives it is the environment's, so an older build under it would
// run.
func activeOf(all, plain []Service) ([]Service, error) {
	active := map[string]bool{}
	for _, s := range plain {
		active[s.Name] = true
	}
	var kept []Service
	for _, s := range all {
		if !active[s.Name] {
			continue
		}
		if s.Shares != "" && !active[s.Shares] {
			return nil, SharedUnbuilt(s.Name, s.Shares)
		}
		kept = append(kept, s)
	}
	return kept, nil
}

// listCompose reads the services of the release at rel through compose config (args), its
// stderr held and read apart by a token of its own (heldRun): devopsy's own lines are the ones it
// proved, never ones that start like them. On a failure compose's words go inside devopsy's error
// (a raw "error while interpolating" line would stand apart from what it fails), devopsy's own
// lines passed on to said as they were said; on a success all of it passes on to said (compose's
// warnings), devopsy's lines as said's own (the session's proof).
//
// The load's failure keeps its kind (LoadFailed), read from the pipe its devopsy wrote it on once
// it ended (LoadKindEnv): its write end closed here after the run, and in the devopsy first
// thing for what it runs, so the read ends with the devopsy.
func listCompose(rel string, door bool, said report.Prover, args ...string) ([]Service, error) {
	kind, tell, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer kind.Close()
	var out bytes.Buffer
	cmd := exec.Command("devopsy", args...)
	cmd.Dir = filepath.Join(rel, codeDir)
	cmd.Env = append(os.Environ(), NoReleaseComposeEnv+"=1", LoadKindEnv+"="+strconv.Itoa(loadKindFD))
	cmd.Stdout = &out
	cmd.ExtraFiles = []*os.File{tell}
	h, err := heldRun(cmd, true)
	tell.Close()
	told, _ := io.ReadAll(io.LimitReader(kind, 16))
	if err := composeSaid(h, err, said); err != nil {
		if code, cerr := strconv.Atoi(strings.TrimSpace(string(told))); cerr == nil {
			return nil, &LoadFailed{Code: code, Err: err}
		}
		return nil, err
	}
	svcs, err := ParseComposeConfig(out.Bytes(), doorBuildsIn(rel, door))
	for i := range svcs {
		svcs[i].BuildKey = BuildKey(svcs[i].BuildSpec, cmd.Dir)
	}
	return svcs, err
}

// composeSaid is what a compose config said, h, once it ended with err, through said
// (report.Logger.Settle): on a success all of it passed on now, compose's warnings among it; on a
// failure one error, devopsy's error line, what it held replayed as it said it (report.Said), or,
// when it proved none, compose's words inside devopsy's error (err with none), devopsy's lines
// passed on first.
func composeSaid(h *report.Held, err error, said report.Prover) error {
	return report.Default().To(said).Settle(h, err, func(words string, err error) error {
		if words == "" {
			return fmt.Errorf("compose config: %w", err)
		}
		return fmt.Errorf("compose config: %s", words)
	})
}

// ParseComposeConfig reads compose config --format json: each service's
// image (compose's name for a build without one: <name>-<service>), in
// the services' order by name. With doorBuilds (doorBuildsIn) a build is
// named as the door's render names it, DoorBuild, whatever image: says:
// a project user's config runs unrendered, so the listing names it once
// here, the only place it is named past the render. A sharer of a build
// (Shared) is named as its builder's build, and one whose image several
// services build refuses (SharedTwice), as the render does.
func ParseComposeConfig(data []byte, doorBuilds bool) ([]Service, error) {
	var cfg struct {
		Name     string
		Services map[string]struct {
			Image      string
			Build      json.RawMessage
			Labels     map[string]string
			PullPolicy string `json:"pull_policy"`
			Profiles   []string
		}
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("compose config: %w", err)
	}
	builds := func(raw json.RawMessage) bool { return len(raw) > 0 && string(raw) != "null" }
	var shared map[string][]string
	if doorBuilds {
		specs := map[string]ImageSpec{}
		for n, c := range cfg.Services {
			specs[n] = ImageSpec{Image: c.Image, Builds: builds(c.Build)}
		}
		shared = Shared(cfg.Name, specs)
	}
	names := make([]string, 0, len(cfg.Services))
	for n := range cfg.Services {
		names = append(names, n)
	}
	sort.Strings(names)
	svcs := make([]Service, 0, len(names))
	for _, n := range names {
		c := cfg.Services[n]
		// Data only with devopsy.data=true, its copy volumes unless its
		// copy label says otherwise (cli.SyncServices refuses what is
		// neither).
		data := c.Labels[DataLabel] == "true"
		method := ""
		if data {
			method = cmp.Or(c.Labels[DataCopyLabel], CopyVolumes)
		}
		svc := Service{Name: n, Ref: c.Image, Build: builds(c.Build), BuildSpec: c.Build, Data: data, Method: method, NeverPull: c.PullPolicy == "never", Profiled: len(c.Profiles) > 0}
		if data {
			svc.DataVersion = c.Labels[DataVersionLabel]
		}
		switch b := shared[n]; {
		case svc.Build && doorBuilds:
			svc.Ref = DoorBuild(cfg.Name, n)
		case len(b) > 1:
			return nil, SharedTwice(n, c.Image, b)
		case len(b) == 1:
			svc.Ref, svc.Shares = DoorBuild(cfg.Name, b[0]), b[0]
		default:
			svc.Ref = BuildName(cfg.Name, n, svc.Ref)
		}
		svcs = append(svcs, svc)
	}
	return svcs, nil
}

// DataLabel and DataCopyLabel are cli's, which this package cannot
// import, CopyVolumes the copy of the service's files and CopyCustom the
// data capability's (cli.CopyVolumes, cli.CopyCustom).
const (
	DataLabel        = "devopsy.data"
	DataCopyLabel    = "devopsy.data.copy"
	CopyVolumes      = "volumes"
	CopyCustom       = "custom"
	DataExcludeLabel = "devopsy.data.exclude"
)
