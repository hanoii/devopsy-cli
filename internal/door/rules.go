// Package door decides what a project user, who has no Docker socket, may ask
// the deploy user to do with Docker: rules on a compose file rendered by that
// user, and a closed list of each verb's flags. Deny by default: a key or a
// flag not listed here refuses the request, so one compose adds later fails
// closed. Nothing here touches Docker or the filesystem.
//
// Rules: internals/door.md.
package door

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/shutdown"
)

// Policy is what the server says of one project user.
type Policy struct {
	// Project is the project this user holds.
	Project string
	// User is its Unix user.
	User string
	// Space is the deploy user's directory for the door, on a mount of its own
	// with nosuid and nodev.
	Space string
	// Tree is the project's release root, which that user owns.
	Tree string
	// UID is the project user's, for what is given it as root (the door's regrant).
	UID string
	// Joinable are shared networks it may join.
	Joinable []string
	// Roles are the roles the admin gave it.
	Roles []string
	// ShutdownPriority is the shutdown priority the admin gave it, none when nil.
	ShutdownPriority *int
	// ForbiddenIDs are host ids no container may run as: a container as a host
	// user's uid is that user's to reach through /proc.
	ForbiddenIDs []int
	// Others are the server's other projects. Names are flat, so one whose name extends
	// this one's would otherwise be this one's to reach: shop-eu's, for shop.
	Others []string
	// Images are the ids of images the project claimed (Action.Claims), the door's
	// record in its space (ImagesFile).
	Images []string
	// Names are the plain names the project's claims last landed, each on the id of its
	// image (images.Familiar's name to the id), from the same record: what a plain name
	// is for this project (ImageRef), whatever the server's own name holds.
	Names map[string]string
	// UIDs are what a container of the request's environment may run as, its uid and gid
	// both: its own claim's and its project's (DEVOPSY_UID, DEVOPSY_PROJECT_UID), read from
	// the server's claims. A compose file is its branch's code, so it gets no other
	// environment's: a pr-* one never runs as prod.
	UIDs []uint32
	// ProjectUIDs are every uid the project's claims hold, for an owner devopsy gives the
	// project's data (the owners form, an rsync's --chown), which the project user asks for.
	ProjectUIDs []uint32
	// EnvUID is the uid an environment of the project's runs as, by its compose name, from
	// its claim (DEVOPSY_UID): what a forward's relay runs as.
	EnvUID func(composeName string) (uint32, bool)
	// EnvValues are the values of the variables exec or run names alone (-e NAME), which the
	// client hands over in the rendered file (TakeEnvValues): compose behind the door gets
	// them in a file of variables (cli.DotenvLine), so a name alone resolves there, never in the
	// door's environment, and its value is on no command line.
	EnvValues map[string]string
	// ImageMode says whether the request's release is in image mode, where a registry serves
	// its builds: the listing names no sharer of one (sharers), and a build runs its image:,
	// so neither does the render name them as built here; asked only of a file with a sharer
	// or a build devopsy's own file does not name, nil for none. A release's record is the project
	// user's to write, and either mode names only images of the project's own or claims one
	// with its logins. Its error, a mode that did not read (a read the request's time ended
	// among them), refuses with that error in the refusal's chain: the mode is never guessed.
	ImageMode func() (bool, error)
	// Vets are the labels of the server's vets (door: vets:), whose labels a vet judges at a
	// start, and Labels those its admin lets through with no vet (door: labels:), each a key or a
	// namespace (MatchesLabel): at a start a service's label under neither, nor devopsy's own, is
	// refused (UncheckedLabel).
	Vets, Labels []string
}

// UnderPrefix says whether the label key is under prefix, in any case: labels are read that
// way by what reads them.
func UnderPrefix(key, prefix string) bool {
	return strings.HasPrefix(strings.ToLower(key), strings.ToLower(prefix))
}

// LetThrough says whether a label key is one the admin lets through with no vet (Labels).
func (p Policy) LetThrough(key string) bool {
	return matchesAny(key, p.Labels)
}

// Vetted says whether a label key is a vet's (Vets).
func (p Policy) Vetted(key string) bool {
	return matchesAny(key, p.Vets)
}

// LabelPasses says whether a label key passes the door's default at a start, a service's or,
// with image, its image's own (one key, one reading for both): image metadata (metadata), a
// label the admin lets through (LetThrough) and compose's own (a service's refused by
// checkLabels, an image's set again on every container) pass both; devopsy's own (devopsy., in
// its case, which the door's rules read exactly) and a vet's (Vetted) pass a service's alone,
// as no vet reads an image's labels.
func (p Policy) LabelPasses(key string, image bool) bool {
	if metadata(key) || p.LetThrough(key) || strings.HasPrefix(key, "com.docker.compose.") {
		return true
	}
	return !image && (strings.HasPrefix(key, "devopsy.") || p.Vetted(key))
}

// UncheckedLabel is the refusal at a start of a service's labels, or its image's, that no
// vet of the server's judges and its admin does not let through (uncheckedLabels, and the door's
// check of an image's): devopsy knows no tool that reads labels (a proxy, a scheduler running
// commands by label), so a label is harmless only by the admin's word, and the door says the
// admin's code with it (report.LabelUnchecked).
type UncheckedLabel struct {
	Service string
	Keys    []string
}

func (u *UncheckedLabel) Error() string {
	if len(u.Keys) == 1 {
		return "refused: " + u.Service + ": the label " + u.Keys[0] + " is one this server neither checks nor lets through"
	}
	return "refused: " + u.Service + ": the labels " + report.JoinAnd(u.Keys) + " are ones this server neither checks nor lets through"
}

// ImagesFile is the door's record of a project user's claimed images, in its space: a line
// an image's id, then, each after a tab, the plain names asked whose last claim landed on it
// (Images, Names). The deploy user's, never the project user's to write.
func (p Policy) ImagesFile() string { return ImagesFileOf(p.Space, p.Project) }

// OwnName says whether a compose name is this project's (<project>-...), and
// no other project's whose name extends this one's.
func (p Policy) OwnName(name string) bool {
	// One word: this names a directory (Mnt).
	if !Extends(name, p.Project) || !Word.MatchString(name) {
		return false
	}
	for _, other := range p.Others {
		if len(other) > len(p.Project) && (name == other || Extends(name, other)) {
			return false
		}
	}
	return true
}

// OwnVolume says whether name is a named volume of this project's as compose names one,
// <compose name>_<key>: the one shape every volume a project makes has (a rendered file's
// top volumes, the door's volume create), so a name of its own with no key is none.
func (p Policy) OwnVolume(name string) bool {
	for i := strings.Index(name, "_"); i > 0; i = next(name, i) {
		if p.OwnName(name[:i]) && Word.MatchString(name[i+1:]) {
			return true
		}
	}
	return false
}

// volumeName is the compose name of the project's that the volume name is of (OwnVolume), ""
// for none.
func (p Policy) volumeName(name string) string {
	for i := strings.Index(name, "_"); i > 0; i = next(name, i) {
		if p.OwnName(name[:i]) && Word.MatchString(name[i+1:]) {
			return name[:i]
		}
	}
	return ""
}

// next is the index of the next _ in name after i, -1 without one.
func next(name string, i int) int {
	j := strings.Index(name[i+1:], "_")
	if j < 0 {
		return -1
	}
	return i + 1 + j
}

// Extends says whether name is under project's names, compose's flat <project>-<rest>: a
// project's own compose name, or another project's whose name starts with it.
func Extends(name, project string) bool { return strings.HasPrefix(name, project+"-") }

// Mnt is the directory of a compose name's entries: every part of it is the
// deploy user's, so a project user cannot replace an entry.
func (p Policy) Mnt(name string) string {
	return filepath.Join(p.Space, "mnt", name)
}

// MntPath reads a real path in the door's mnts, the one rule for what is one: a mnt of this
// project's, <space>/mnt/<compose name> (entry ""), or one of its entries,
// <space>/mnt/<compose name>/<entry>, the entry a Word. Anything else under the mnts (deeper,
// another's, a name no Word) is none of them.
func (p Policy) MntPath(real string) (name, entry string, ok bool) {
	rest, in := strings.CutPrefix(real, filepath.Join(p.Space, "mnt")+"/")
	if !in {
		return "", "", false
	}
	name, entry, nested := strings.Cut(rest, "/")
	if !p.OwnName(name) || nested && !Word.MatchString(entry) {
		return "", "", false
	}
	return name, entry, true
}

// NameOf is the compose name of an environment at a real path in this user's
// tree, from nothing else (Target.ComposeName): <tree>/<environment> is
// <project>-<environment>, <tree>/<instance>/<environment> has its instance too.
func (p Policy) NameOf(real string) (string, error) {
	rel, ok := strings.CutPrefix(real, strings.TrimRight(p.Tree, "/")+"/")
	parts := strings.Split(rel, "/")
	if !ok || len(parts) > 2 {
		return "", refuse("not an environment of this project's: %s", real)
	}
	for _, part := range parts {
		if !nameWord.MatchString(part) {
			return "", refuse("not an environment of this project's: %s", real)
		}
	}
	name := p.Project + "-" + strings.Join(parts, "-")
	if !p.OwnName(name) {
		return "", refuse("not an environment of this project's: %s", real)
	}
	return name, nil
}

var nameWord = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// Clones is the directory of this project's reflink clones: on the data's
// filesystem, the deploy user's, as a clone holds other uids' files.
func (p Policy) Clones() string {
	return filepath.Join(p.Space, "clones", p.Project)
}

// Sealed is the directory of this project's read-only copies.
func (p Policy) Sealed() string {
	return filepath.Join(p.Space, "sealed", p.Project)
}

// InTree says whether a real path is in the tree this user owns.
func (p Policy) InTree(real string) bool {
	return strings.HasPrefix(real, strings.TrimRight(p.Tree, "/")+"/")
}

// Paths is what the rules ask of the filesystem, on the project user's rights:
// where a path ends, and a copy of it out of that user's reach.
type Paths interface {
	// Real resolves a path as the project user sees it. Its answer is believed
	// only for a path whose every part is the deploy user's.
	Real(path string) (string, error)
	// Seal copies a path of the project's, by content, into the deploy user's
	// space, and returns the copy's path.
	Seal(path string) (string, error)
	// Within refuses a path rel under a sealed copy root that crosses a link on its
	// way, or is one: a copy keeps the links it holds, as a bind needs.
	Within(root, rel string) error
}

// Refusal is a request the door turns down, the error it was made from in its chain (Unwrap):
// what a caller's Paths answered (a read whose time ran out) keeps its kind there.
type Refusal struct {
	Why string
	err error
}

func (r *Refusal) Error() string { return "refused: " + r.Why }

func (r *Refusal) Unwrap() error { return r.err }

// refuse is a Refusal in format's words, an error args give by %w kept in its chain.
func refuse(format string, args ...any) error {
	e := fmt.Errorf(format, args...)
	return &Refusal{Why: e.Error(), err: errors.Unwrap(e)}
}

// topKeys and serviceKeys are what a rendered file may hold. What compose does
// as whoever runs it (env_file, extends, label_file, provider, include) is not
// here, and a rendered file has no need of it: the project user read those.
var topKeys = []string{"name", "services", "networks", "volumes"}

var serviceKeys = []string{
	"attach", "build", "cap_add", "cap_drop", "command", "cpus", "depends_on", "deploy", "domainname",
	"entrypoint", "environment", "expose", "extra_hosts", "group_add", "healthcheck", "hostname", "image",
	"init", "labels", "logging", "mem_limit", "network_mode", "networks", "pids_limit", "ports", "post_start",
	"pre_stop", "profiles", "pull_policy", "read_only", "restart", "security_opt", "shm_size", "stdin_open",
	"stop_grace_period", "stop_signal", "sysctls", "tmpfs", "tty", "ulimits", "user", "volumes", "working_dir",
}

// buildKeys are what a build may hold: its client reads the context with the
// deploy user's rights. A secret or an ssh agent would be that user's.
// Labels go on the image and from it on every container, past what reads a service's.
// additional_contexts only as another service's build of the same file (checkBuild).
var buildKeys = []string{"additional_contexts", "args", "context", "dockerfile", "no_cache", "pull", "target"}

var numericUser = regexp.MustCompile(`^(\d+):(\d+)$`)

// CheckFile checks a rendered compose file for verb and changes it to what
// compose then runs: a build's block gone but for the build verb, bind sources
// pinned. Every refusal is returned, in the order of the file.
func CheckFile(file map[string]any, p Policy, verb string, paths Paths) []error {
	var errs []error
	fail := func(format string, args ...any) { errs = append(errs, refuse(format, args...)) }
	// Compose interpolates what it reads, after these checks: a rendered file holds only
	// `$$`, and anything else is the caller's, to mean one thing here and another there.
	if bad := variableIn(file); bad != "" {
		fail("a variable in a rendered file: %s", bad)
		return errs
	}
	name, _ := file["name"].(string)
	if !p.OwnName(name) {
		fail("another project's name: %s", name)
	}
	for _, k := range sortedKeys(file) {
		if !slices.Contains(topKeys, k) && !strings.HasPrefix(k, "x-") {
			fail("top: %s", k)
		}
	}
	checkTopVolumes(file, name, fail)
	checkTopNetworks(file, name, p, fail)
	services, _ := file["services"].(map[string]any)
	shared, err := sharers(name, services, p)
	if err != nil {
		fail("the release's mode: %w", err)
		return errs
	}
	for _, svc := range sortedKeys(services) {
		s, ok := services[svc].(map[string]any)
		if !ok {
			fail("%s: not a service", svc)
			continue
		}
		checkService(file, name, svc, s, shared[svc], p, verb, paths, fail)
		if StartsContainers(verb) {
			if u := uncheckedLabels(svc, s, p, fail); u != nil {
				errs = append(errs, u)
			}
		}
	}
	return errs
}

// dropUnset takes out of m's key (an environment, a build's args, in either form) every
// variable named with no value: a map's null, a list's entry without =.
func dropUnset(m map[string]any, key string) {
	switch v := m[key].(type) {
	case map[string]any:
		maps.DeleteFunc(v, func(_ string, x any) bool { return x == nil })
	case []any:
		m[key] = slices.DeleteFunc(v, func(x any) bool {
			e, ok := x.(string)
			return ok && !strings.Contains(e, "=")
		})
	}
}

// uncheckedLabels is the refusal of a service's labels at a start that do not pass the door's
// default (Policy.LabelPasses) and that the admin could let through (Policy.AdminCanLetThrough),
// nil for none; one no admin can is refused by fail alone, as only the project can fix it. Only
// at a start, as a vet runs there only: a verb that starts nothing reads and takes down what runs.
func uncheckedLabels(svc string, s map[string]any, p Policy, fail func(string, ...any)) error {
	var keys []string
	labels, _ := s["labels"].(map[string]any)
	for _, k := range sortedKeys(labels) {
		switch {
		case p.LabelPasses(k, false):
		case p.AdminCanLetThrough(k):
			keys = append(keys, k)
		default:
			fail("%s: label %s", svc, k)
		}
	}
	if keys == nil {
		return nil
	}
	return &UncheckedLabel{Service: svc, Keys: keys}
}

// sharers are the services of a file that share a build's image (images.Shared: no build:,
// their image: the name a service's build has), each with the services that build it, in a
// release that builds (none in image mode, as its listing names none), else the error of a
// mode that did not read; one devopsy's own file names (named) keeps its name.
func sharers(name string, services map[string]any, p Policy) (map[string][]string, error) {
	specs := map[string]images.ImageSpec{}
	for svc, v := range services {
		s, _ := v.(map[string]any)
		image, _ := s["image"].(string)
		specs[svc] = images.ImageSpec{Image: image, Builds: s["build"] != nil}
	}
	shared := images.Shared(name, specs)
	for svc := range shared {
		if p.named(specs[svc].Image) {
			delete(shared, svc)
		}
	}
	if len(shared) == 0 {
		return nil, nil
	}
	if image, err := p.imageMode(); err != nil || image {
		return nil, err
	}
	return shared, nil
}

// imageMode is ImageMode's answer, false without one.
func (p Policy) imageMode() (bool, error) {
	if p.ImageMode == nil {
		return false, nil
	}
	return p.ImageMode()
}

// named says whether image is one devopsy's own file gives a service, which the render keeps:
// a pin (image mode's pull, a pulled image held) or a name only the project writes (a
// release's bookmark, a hold, another environment's build).
func (p Policy) named(image string) bool {
	return images.Pinned(image) || p.OwnRef(image)
}

// variableIn is a string of the file, keys included, holding a `$` not doubled.
func variableIn(v any) string {
	switch x := v.(type) {
	case string:
		if strings.Contains(strings.ReplaceAll(x, "$$", ""), "$") {
			return x
		}
	case []any:
		for _, e := range x {
			if bad := variableIn(e); bad != "" {
				return bad
			}
		}
	case map[string]any:
		for k, e := range x {
			if bad := variableIn(k); bad != "" {
				return bad
			}
			if bad := variableIn(e); bad != "" {
				return bad
			}
		}
	}
	return ""
}

// Each of these is deny by default too: a key the rules do not read is not there.
var (
	topVolumeKeys  = []string{"name", "labels"}
	topNetworkKeys = []string{"name", "external", "internal", "driver", "labels", "attachable", "enable_ipv6", "ipam"}
	netKeys        = []string{"aliases", "gw_priority", "priority", "ipv4_address", "ipv6_address"}
	mountKeys      = []string{"type", "source", "target", "read_only", "bind", "volume", "tmpfs", "consistency"}
	bindKeys       = []string{"create_host_path"}
	volumeKeys     = []string{"nocopy", "subpath"}
	tmpfsKeys      = []string{"size", "mode"}
)

// unknownKey is a key of m not in known.
func unknownKey(m map[string]any, known []string) string {
	for _, k := range sortedKeys(m) {
		if !slices.Contains(known, k) {
			return k
		}
	}
	return ""
}

func checkTopVolumes(file map[string]any, name string, fail func(string, ...any)) {
	volumes, _ := file["volumes"].(map[string]any)
	for _, key := range sortedKeys(volumes) {
		v, _ := volumes[key].(map[string]any)
		n, _ := v["name"].(string)
		labels, _ := v["labels"].(map[string]any)
		reserved := slices.ContainsFunc(sortedKeys(labels), reservedVolumeLabel)
		if unknownKey(v, topVolumeKeys) != "" || !strings.HasPrefix(n, name+"_") || reserved {
			fail("volume %s: not the project's plain volume", key)
		}
	}
}

func checkTopNetworks(file map[string]any, name string, p Policy, fail func(string, ...any)) {
	networks, _ := file["networks"].(map[string]any)
	for _, key := range sortedKeys(networks) {
		n, _ := networks[key].(map[string]any)
		nm, _ := n["name"].(string)
		if k := notBool(n, "external", "internal", "attachable", "enable_ipv6"); k != "" {
			fail("network %s: %s must be true or false", key, k)
			continue
		}
		// Compose's and devopsy's labels are theirs to set, as on a volume.
		if labels, _ := n["labels"].(map[string]any); slices.ContainsFunc(sortedKeys(labels), reservedVolumeLabel) {
			fail("network %s: a label of compose's or devopsy's", key)
		}
		if truthy(n["external"]) {
			if !slices.Contains(p.Joinable, nm) {
				fail("network %s: %s is another's, which this project joins only when the server's admin lets it (joinable: in its project user's entry)", key, nm)
			}
			continue
		}
		driver, _ := n["driver"].(string)
		ipam, _ := n["ipam"].(map[string]any)
		// No IPv6 of its own either: fewer paths across the server to keep shut.
		if !strings.HasPrefix(nm, name+"_") || unknownKey(n, topNetworkKeys) != "" || len(ipam) > 0 || (driver != "" && driver != "bridge") || truthy(n["enable_ipv6"]) {
			fail("network %s: not the project's plain network: %s", key, nm)
		}
	}
}

func checkService(file map[string]any, name, svc string, s map[string]any, shares []string, p Policy, verb string, paths Paths, fail func(string, ...any)) {
	// Compose reads other forms of these too, which the rules would not read at all.
	for _, want := range []struct {
		key   string
		ok    func(any) bool
		shape string
	}{
		{"labels", isMap, "a map"}, {"networks", isMap, "a map"}, {"volumes", isList, "a list"}, {"security_opt", isList, "a list"},
		{"cap_add", isList, "a list"}, {"ports", isList, "a list"}, {"group_add", isList, "a list"},
		{"post_start", isList, "a list"}, {"pre_stop", isList, "a list"}, {"deploy", isMap, "a map"}, {"logging", isMap, "a map"},
	} {
		if v := s[want.key]; v != nil && !want.ok(v) {
			fail("%s: %s must be %s", svc, want.key, want.shape)
		}
	}
	// A list entry that interpolated to nothing renders as a key compose then refuses.
	if labels, ok := s["labels"].(map[string]any); ok {
		delete(labels, "")
	}
	// A variable named with no value is one the caller's render left unset: compose behind the
	// door would give it the door's own (the deploy user's HOME), so it goes, as unset.
	dropUnset(s, "environment")
	if b, ok := s["build"].(map[string]any); ok {
		dropUnset(b, "args")
	}
	switch b := s["build"]; {
	case b == nil && len(shares) > 0 && verb != "pull":
		// A sharer of a build runs that build, by the name this render gives it: the name it
		// wrote is a registry's, which only compose's build of it ever meant. Two builds of
		// its name are two images here, and the name says neither. A pull leaves it as it is:
		// in image mode a registry serves the name to the builder and to it alike.
		if len(shares) > 1 {
			image, _ := s["image"].(string)
			fail("%s", images.SharedTwiceLine(svc, image, shares))
		} else {
			s["image"] = images.DoorBuild(name, shares[0])
		}
	case b == nil:
	case verb == "build":
		block, _ := b.(map[string]any)
		services, _ := file["services"].(map[string]any)
		checkBuild(svc, block, services, p, paths, fail)
		// A build writes devopsy's name for it in the server's one image store, whatever
		// image: says: under a host no registry serves, so no name a project writes is one
		// a registry's pull writes too, or another project reads. Devopsy's own file may name
		// its release's bookmark of that name, which a start then runs: a build by hand lands
		// there, as any project's does.
		if image, _ := s["image"].(string); !p.ownHold(image) || images.RepoOf(image) != images.DoorBuild(name, svc) {
			s["image"] = images.DoorBuild(name, svc)
		}
	case verb == "pull":
		// The door's pull reads only whether a service builds (PlanPull): nothing of the
		// block is read, and no compose runs it.
	default:
		// A build is its own request. Its image is the build's name, unless devopsy's own
		// file holds the service on a pin (image mode's pull, a pulled image held) or on a
		// name of this project's own (a hold, another environment's build), or the release is
		// in image mode, where a registry serves its image: (a build only under a profile,
		// which no release pulls and devopsy's file does not pin), claimed as any registry's.
		delete(s, "build")
		if image, _ := s["image"].(string); !p.named(image) {
			registry := false
			if image != "" {
				var err error
				if registry, err = p.imageMode(); err != nil {
					fail("%s: the release's mode: %w", svc, err)
					break
				}
			}
			if !registry {
				s["image"] = images.DoorBuild(name, svc)
			}
		}
	}
	for _, k := range sortedKeys(s) {
		if !slices.Contains(serviceKeys, k) && !strings.HasPrefix(k, "x-") {
			fail("%s: %s, a key a project user's service may not hold", svc, k)
		}
	}
	// The name goes to Docker's commands as a word, so it is none of their flags.
	if image, ok := s["image"].(string); ok && strings.HasPrefix(image, "-") {
		fail("%s: an image named like a flag: %s", svc, image)
	}
	// A pull writes each name in the server's one image store, as a claim does: never one a
	// project alone writes (Claimable), checked for every service before the first claim. One
	// of its own (a release's bookmark, a hold, its build's name: what devopsy's own file names
	// for what it built) is no registry's to pull, and PlanPull leaves it out.
	if image, _ := s["image"].(string); verb == "pull" && image != "" && !p.OwnRef(image) {
		if err := p.Claimable(image); err != nil {
			fail("%s: %s", svc, strings.TrimPrefix(err.Error(), "refused: "))
		}
	}
	checkIdentity(svc, s, p, fail)
	checkLimits(svc, s, fail)
	// Never Docker's default bridge, docker0: every service with it shares it, and talks to
	// the others' ports there, under none of the project's names.
	if nm, _ := s["network_mode"].(string); nm != "" && nm != "none" {
		fail("%s: network_mode %s", svc, nm)
	}
	if len(list(s["ports"])) > 0 {
		fail("%s: ports: a project publishes none, Traefik reaches it", svc)
	}
	if d, ok := s["deploy"].(map[string]any); ok {
		for _, k := range sortedKeys(d) {
			if k != "resources" {
				fail("%s: deploy holds only resources", svc)
			}
		}
	}
	if len(mapOf(s["sysctls"])) > 0 || len(list(s["sysctls"])) > 0 {
		fail("%s: sysctls, which a project user's service may not set", svc)
	}
	if len(list(s["group_add"])) > 0 {
		fail("%s: group_add, which a project user's service may not set", svc)
	}
	if l, ok := s["logging"].(map[string]any); ok {
		if d, _ := l["driver"].(string); d != "" && d != "json-file" && d != "local" {
			fail("%s: a log driver: %s", svc, d)
		}
	}
	checkLabels(svc, s, p, fail)
	// The image a start runs is the one whose labels the door read: compose pulling or
	// building one of its own at the start would run another (checkImageLabels).
	if pp, _ := s["pull_policy"].(string); pp != "" && pp != "missing" && pp != "never" && pp != "if_not_present" {
		fail("%s: pull_policy %s: pull or build first, then start", svc, pp)
	}
	for _, key := range []string{"post_start", "pre_stop"} {
		for _, h := range list(s[key]) {
			hook, _ := h.(map[string]any)
			for _, k := range sortedKeys(hook) {
				if k != "command" {
					fail("%s: a hook may hold only its command", svc)
				}
			}
		}
	}
	checkAliases(file, svc, s, p, fail)
	for _, m := range list(s["volumes"]) {
		v, ok := m.(map[string]any)
		if !ok {
			fail("%s: a mount must be a map", svc)
			continue
		}
		// A bind's propagation reaches the host's mounts, whatever its path.
		if k := unknownKey(v, mountKeys); k != "" {
			fail("%s: a mount: %s", svc, k)
		}
		for key, known := range map[string][]string{"bind": bindKeys, "volume": volumeKeys, "tmpfs": tmpfsKeys} {
			if opts, ok := v[key].(map[string]any); ok {
				if k := unknownKey(opts, known); k != "" {
					fail("%s: a mount's %s: %s", svc, key, k)
				}
			} else if v[key] != nil {
				fail("%s: a mount's %s must be a map", svc, key)
			}
		}
		switch t, _ := v["type"].(string); t {
		case "bind":
			checkBind(svc, name, v, p, paths, StartsContainers(verb), fail)
			// Docker never makes a bind's source: the door makes what it binds (an entry, a
			// sealed copy) before compose runs, so a source gone in the meantime (a sealed copy
			// pruned as another environment chose it) fails the start, never binds an empty
			// directory of root's in its place.
			opts, _ := v["bind"].(map[string]any)
			if opts == nil {
				opts = map[string]any{}
			}
			opts["create_host_path"] = false
			v["bind"] = opts
		case "volume", "tmpfs":
		default:
			fail("%s: a mount of type %s", svc, t)
		}
	}
}

// ulimitKeys are limits, deny by default: rtprio and nice are the opposite, a priority
// over every other project's container on the host.
var ulimitKeys = []string{"as", "core", "cpu", "data", "fsize", "locks", "memlock", "msgqueue", "nofile", "nproc", "rss", "sigpending", "stack"}

// resourceKeys are a limit's or a reservation's: a device is the host's, whatever key.
var resourceKeys = []string{"cpus", "memory", "pids"}

func checkLimits(svc string, s map[string]any, fail func(string, ...any)) {
	if v := s["ulimits"]; v != nil {
		if !isMap(v) {
			fail("%s: ulimits must be a map", svc)
		} else if k := unknownKey(mapOf(v), ulimitKeys); k != "" {
			fail("%s: ulimits: %s", svc, k)
		}
	}
	resources := mapOf(mapOf(s["deploy"])["resources"])
	for _, key := range sortedKeys(resources) {
		if key != "limits" && key != "reservations" {
			fail("%s: deploy resources: %s", svc, key)
			continue
		}
		if k := unknownKey(mapOf(resources[key]), resourceKeys); k != "" {
			fail("%s: deploy resources: %s", svc, k)
		}
	}
}

func checkIdentity(svc string, s map[string]any, p Policy, fail func(string, ...any)) {
	user, _ := s["user"].(string)
	if user == "" {
		fail(`%s: no user:, where this environment's uid goes, as uid and gid ("${DEVOPSY_UID:?}:${DEVOPSY_UID:?}", or DEVOPSY_PROJECT_UID)`, svc)
	} else if why := p.userRefused(user, p.UIDs); why != "" {
		fail("%s: user %s", svc, why)
	}
	// Without no-new-privileges a setuid image writes a root binary onto the host.
	opts := list(s["security_opt"])
	if len(opts) != 1 || (opts[0] != "no-new-privileges" && opts[0] != "no-new-privileges:true") {
		fail("%s: security_opt must be no-new-privileges alone, as security_opt: [no-new-privileges]", svc)
	}
	for _, c := range list(s["cap_add"]) {
		if c != "NET_BIND_SERVICE" {
			fail("%s: cap_add %v: NET_BIND_SERVICE is the one capability a project user's service may add", svc, c)
		}
	}
}

// ProjectIDMin and ProjectIDMax bound the ids --project-users add gives a project user and
// its group: no container runs as one (userRefused), so a project user made later never
// takes the uid of a container already running, whose environment, root and descriptors its
// processes would then read through /proc.
const (
	ProjectIDMin = 50000
	ProjectIDMax = 59999
)

// EndUID is the real and saved uid the end of a project user's processes takes (cmd/devopsy's
// endUIDKill), so that none of the user's processes may signal it: no container of the door's
// runs as it, so the end's kill(-1), which reaches whatever runs as that uid too, takes nothing
// of another project's.
const EndUID = 2147483646

// userRefused says why a container may not run as user, or nothing: a user is numbers
// only, since a name is the image's to map (to 0, say), never root, an id of the host's
// (ForbiddenIDs), whose processes it would reach through /proc, or one of the project users'
// range, a user's to come, and no larger than a uid can be; and one of allowed, uid and gid
// the same number, so no other tenant's container shares it. One check for a service's
// user:, exec's -u (allowed: UIDs) and an owner devopsy gives data (ProjectUIDs).
func (p Policy) userRefused(user string, allowed []uint32) string {
	m := numericUser.FindStringSubmatch(user)
	if m == nil {
		return fmt.Sprintf(`%q: a name, where this environment's uid goes in numbers, as uid and gid ("${DEVOPSY_UID:?}:${DEVOPSY_UID:?}", or DEVOPSY_PROJECT_UID)`, user)
	}
	for _, s := range m[1:] {
		id, err := strconv.Atoi(s)
		switch {
		case err != nil || id > 2147483647:
			return user + ": an id past what a uid can be"
		case id == 0 || id == EndUID || slices.Contains(p.ForbiddenIDs, id):
			return user + `: an id of the host's, where this environment's uid goes, as uid and gid ("${DEVOPSY_UID:?}:${DEVOPSY_UID:?}", or DEVOPSY_PROJECT_UID)`
		case id >= ProjectIDMin && id <= ProjectIDMax:
			return fmt.Sprintf("%s: in %d to %d, the project users' ids", user, ProjectIDMin, ProjectIDMax)
		}
	}
	if len(allowed) == 0 {
		return user + ": no uid is claimed for this environment, which a load of its release claims"
	}
	uid, _ := strconv.ParseUint(m[1], 10, 32)
	if m[1] != m[2] || !slices.Contains(allowed, uint32(uid)) {
		return fmt.Sprintf(`%s: not this environment's uid, given as uid and gid: "${DEVOPSY_UID:?}:${DEVOPSY_UID:?}", or DEVOPSY_PROJECT_UID`, user)
	}
	return ""
}

func checkLabels(svc string, s map[string]any, p Policy, fail func(string, ...any)) {
	labels, _ := s["labels"].(map[string]any)
	for _, k := range sortedKeys(labels) {
		if strings.HasPrefix(k, "com.docker.compose.") || k == envLabel || k == taskLabel || k == DoorLabel {
			fail("%s: label %s", svc, k)
		}
		// A role is the admin's to give: others import from whoever claims it.
		if v, _ := labels[k].(string); k == "devopsy.role" && !slices.Contains(p.Roles, v) {
			fail("%s: the role %s is not this project's", svc, v)
		}
		// So is a shutdown priority: it says when the others stop and start.
		if v, _ := labels[k].(string); k == shutdown.PriorityLabel && !p.givenPriority(v) {
			fail("%s: the shutdown priority %s is not this project's", svc, v)
		}
	}
}

// givenPriority says whether v is the shutdown priority the admin gave the project.
func (p Policy) givenPriority(v string) bool {
	n, err := shutdown.ParsePriority(v)
	return err == nil && p.ShutdownPriority != nil && n == *p.ShutdownPriority
}

// checkAliases refuses an alias on a network others share: it would answer for
// their names. So would the service's own name, which compose makes an alias on each
// of its networks: there it is one of this project's (OwnName).
func checkAliases(file map[string]any, svc string, s map[string]any, p Policy, fail func(string, ...any)) {
	networks, _ := file["networks"].(map[string]any)
	nets, _ := s["networks"].(map[string]any)
	// No networks of its own, the key absent, empty or null: compose puts it on its default,
	// unless the file makes that one shared. The key's content counts, never its presence.
	if len(nets) == 0 && s["network_mode"] == nil {
		nets = map[string]any{"default": nil}
	}
	for _, net := range sortedKeys(nets) {
		top, _ := networks[net].(map[string]any)
		opts, _ := nets[net].(map[string]any)
		// Every name a container answers for on a shared network is one of the project's: its
		// service's (compose's alias), no alias, and its hostname, which Docker's DNS answers
		// for there too (with its domainname, a name of no one's rule).
		if truthy(top["external"]) && !p.OwnName(svc) {
			fail("%s: on the shared network %s, a service is named %s-<name>: compose answers for its name there", svc, net, p.Project)
		}
		// Lowercase, as Docker's DNS reads any case alike and OwnName does not.
		if h, ok := s["hostname"]; truthy(top["external"]) && h != nil {
			name, _ := h.(string)
			if !ok || name == "" || strings.ToLower(name) != name || !p.OwnName(name) {
				fail("%s: on the shared network %s, its hostname %v is no name of %s's: Docker answers for it there", svc, net, h, p.Project)
			}
		}
		if truthy(top["external"]) && strings.ToLower(svc) != svc {
			fail("%s: on the shared network %s, a service's name in lowercase: Docker answers for it in any case", svc, net)
		}
		if truthy(top["external"]) && s["domainname"] != nil {
			fail("%s: a domainname on the shared network %s", svc, net)
		}
		if k := unknownKey(opts, netKeys); k != "" {
			fail("%s: network %s: %s", svc, net, k)
		}
		if truthy(top["external"]) && len(list(opts["aliases"])) > 0 {
			fail("%s: an alias on the shared network %s", svc, net)
		}
		// So is another's address: its owner's next start then fails on it.
		if truthy(top["external"]) && (opts["ipv4_address"] != nil || opts["ipv6_address"] != nil) {
			fail("%s: a fixed address on the shared network %s", svc, net)
		}
	}
}

// StartsContainers says whether verb makes containers (up, create, run), the only verbs whose
// file's binds the daemon binds, and whose images and vets the door checks before compose.
func StartsContainers(verb string) bool {
	return verb == "up" || verb == "create" || verb == "run"
}

// checkBind allows an entry of this compose name, or a read-only part of the
// project's tree, and leaves in the file a path with no part the project user
// can change: the daemon resolves a bind at each start, so a link swapped in
// later would otherwise take a restart anywhere. The read-only part is sealed only when
// the verb makes containers (seal): any other binds nothing, and a copy for it would be a
// read, an extract and a hash for nothing; its path is checked all the same.
func checkBind(svc, name string, v map[string]any, p Policy, paths Paths, seal bool, fail func(string, ...any)) {
	src, _ := v["source"].(string)
	real, err := paths.Real(src)
	if err != nil {
		fail("%s: %s: %w", svc, src, err)
		return
	}
	// Believed only clean: a `..` in it would mean something else to the daemon.
	if !cleanPath(real) {
		fail("%s: a host path: %s", svc, src)
		return
	}
	if n, entry, ok := p.MntPath(real); ok && n == name && entry != "" {
		v["source"] = real
		return
	}
	if p.InTree(real) && truthy(v["read_only"]) {
		if !seal {
			v["source"] = real
			return
		}
		sealed, err := paths.Seal(real)
		if err != nil {
			fail("%s: sealing %s: %v", svc, src, err)
			return
		}
		v["source"] = sealed
		return
	}
	fail("%s: a host path: %s: a bind is an entry of mnt (./mnt/<name>), or read-only in the release", svc, src)
}

// KeepsSealed says whether verb starts containers already made (restart, start), each of them
// on the sealed copies it was made with, whatever the release holds now.
func KeepsSealed(verb string) bool {
	return verb == "restart" || verb == "start"
}

// ReleaseBind is a service's read-only bind of the release: its real path in the project's
// tree (Source) and where the service's containers have it (Target).
type ReleaseBind struct{ Service, Source, Target string }

// ReleaseBinds are the read-only binds of the release in a file CheckFile checked for a verb
// that seals nothing (checkBind leaves their real paths), of the services argv names, every
// service of the file when it names none: what a restart's or a start's containers hold a
// sealed copy of.
func (p Policy) ReleaseBinds(file map[string]any, argv []string) []ReleaseBind {
	services := mapOf(file["services"])
	named := operands(argv)
	var binds []ReleaseBind
	for _, svc := range sortedKeys(services) {
		if len(named) > 0 && !slices.Contains(named, svc) {
			continue
		}
		for _, m := range list(mapOf(services[svc])["volumes"]) {
			v := mapOf(m)
			src, _ := v["source"].(string)
			target, _ := v["target"].(string)
			if t, _ := v["type"].(string); t == "bind" && truthy(v["read_only"]) && p.InTree(src) && target != "" {
				binds = append(binds, ReleaseBind{svc, src, target})
			}
		}
	}
	return binds
}

func checkBuild(svc string, b map[string]any, services map[string]any, p Policy, paths Paths, fail func(string, ...any)) {
	for _, k := range sortedKeys(b) {
		if !slices.Contains(buildKeys, k) {
			fail("%s: build: %s", svc, k)
		}
	}
	checkContexts(svc, b["additional_contexts"], services, fail)
	ctx, _ := b["context"].(string)
	real, err := paths.Real(ctx)
	if err != nil {
		fail("%s: build: %s: %w", svc, ctx, err)
		return
	}
	if !p.InTree(real) {
		fail("%s: build: a context outside its release: %s", svc, ctx)
		return
	}
	dockerfile, _ := b["dockerfile"].(string)
	if dockerfile == "" {
		dockerfile = "Dockerfile"
	}
	df, err := paths.Real(filepath.Join(real, dockerfile))
	if err != nil {
		fail("%s: build: %s: %w", svc, dockerfile, err)
		return
	}
	if !strings.HasPrefix(df, real+"/") {
		fail("%s: build: a Dockerfile outside its context: %s", svc, dockerfile)
		return
	}
	sealed, err := paths.Seal(real)
	if err != nil {
		fail("%s: sealing %s: %v", svc, ctx, err)
		return
	}
	// What compose's client opens in the sealed copy as the deploy user, the Dockerfile and
	// its ignore files: a directory on the way that became a link after the check above (the
	// copy is a tar the project user makes later) would read any file that user reads, its
	// lines coming back in BuildKit's parse error.
	rel := strings.TrimPrefix(df, real+"/")
	for _, f := range []string{rel, ".dockerignore", rel + ".dockerignore"} {
		if err := paths.Within(sealed, f); err != nil {
			fail("%s: build: %s in its sealed context: %v", svc, f, err)
			return
		}
	}
	b["context"] = sealed
	b["dockerfile"] = rel
}

// checkContexts takes a build's additional_contexts only as another service of the same file
// that builds (service:<name>), compose's way to build on that build, which runs on the
// project's own builder from its own release, under the project's own name for it: never a
// path (the client reads it with the deploy user's rights, outside the sealed context), an
// image (docker-image://, which a project's builder fetches from a registry with its logins,
// past a claim), a URL or another form compose adds later.
func checkContexts(svc string, v any, services map[string]any, fail func(string, ...any)) {
	if v == nil {
		return
	}
	contexts, ok := v.(map[string]any)
	if !ok {
		fail("%s: build: additional_contexts must be a map", svc)
		return
	}
	for _, name := range sortedKeys(contexts) {
		value, _ := contexts[name].(string)
		other, isService := strings.CutPrefix(value, "service:")
		target, _ := services[other].(map[string]any)
		switch {
		case !Word.MatchString(name):
			fail("%s: build: additional_contexts: a name not one word: %q", svc, name)
		case !isService:
			fail("%s: build: additional_contexts: %s: only another service's build (service:<name>): %q", svc, name, value)
		case other == svc || target == nil || target["build"] == nil:
			fail("%s: build: additional_contexts: %s: no other service of this file that builds: %q", svc, name, value)
		}
	}
}

// HasContexts says whether a file's build holds additional_contexts (checkContexts): the
// door's side checks that the compose it runs reads them as CheckFile does.
func HasContexts(file map[string]any) bool {
	services, _ := file["services"].(map[string]any)
	for _, sv := range services {
		s, _ := sv.(map[string]any)
		if b, ok := s["build"].(map[string]any); ok && b["additional_contexts"] != nil {
			return true
		}
	}
	return false
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func list(v any) []any {
	l, _ := v.([]any)
	return l
}

func mapOf(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func cleanPath(p string) bool {
	return filepath.IsAbs(p) && filepath.Clean(p) == p
}

func isMap(v any) bool {
	_, ok := v.(map[string]any)
	return ok
}

func isList(v any) bool {
	_, ok := v.([]any)
	return ok
}

// notBool is the first of keys m holds as anything but a boolean. Compose reads a word for one
// too ("true", "yes", "on"), which truthy reads as false: a key the rules read so is refused
// in any other form.
func notBool(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			if _, b := v.(bool); !b {
				return k
			}
		}
	}
	return ""
}

func truthy(v any) bool {
	b, ok := v.(bool)
	return ok && b
}
