package door

import (
	"slices"
	"strconv"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// A forward's relay (--forward): devopsy itself, the binary mounted read-only, in the network
// and process namespaces of a service's container, unprivileged and read-only, carrying
// connections to that container's loopback over the session's stdio. The first util
// container with a network, a container's own, so its fixed command is its whole boundary:
// it dials 127.0.0.1 and nothing else. Its life is its target's (the shared pid namespace:
// the kernel kills it when the target's init exits; in a namespace not the target's own, the
// relay watches the target's process, TargetPID) and its session's (its stdin).

// RelayFlag is the relay's flag: `/devopsy --forward-relay <port> <beat> [<pid> <start>]`.
const RelayFlag = "--forward-relay"

// RelayBinary is where the relay's container holds devopsy.
const RelayBinary = "/devopsy"

// RelayTask is the relay's devopsy.task.
const RelayTask = "forward"

// RelayMaxBeat is the longest beat a relay takes, in seconds: remote.HeartbeatEvery's
// default. A longer one would keep a silently cut session's relay, and the deploy user's
// docker client with it, until TCP gives up.
const RelayMaxBeat = 5

// Relay is one relay's container.
type Relay struct {
	// Target is the full id of the container whose namespaces it joins.
	Target string
	// UID is what it runs as, uid and gid: the target's environment's own.
	UID uint32
	// Devopsy is devopsy's binary on the host, mounted at RelayBinary.
	Devopsy string
	// Env is the target's compose name (devopsy.env), Name the container's name.
	Env, Name string
	// Port is the target's port it dials on 127.0.0.1, Beat the session's beat in seconds.
	Port, Beat int
	// Image is devopsy's util image.
	Image string
	// TargetPID and TargetStart are the target's process in a pid namespace not its own (a
	// pid: of the host's or another service's), as the relay sees it there, and its start in
	// /proc: the relay ends itself once that process is gone, which the kernel does not do for
	// it. 0 for a target in its own namespace. Never a project user's: pid is no service key
	// of theirs, and the door takes only the line without them.
	TargetPID   int
	TargetStart string
}

// Run is docker's arguments for the relay, devopsy's own and the door's alike.
func (r Relay) Run() []string {
	uid := strconv.FormatUint(uint64(r.UID), 10)
	return slices.Concat([]string{"run", "--rm", "-i"}, UtilNoPull, []string{
		"--network", "container:" + r.Target, "--pid", "container:" + r.Target,
		"--read-only", "--cap-drop", "ALL", "--security-opt", "no-new-privileges",
		"--user", uid + ":" + uid,
		"--mount", "type=bind,source=" + r.Devopsy + ",target=" + RelayBinary + ",readonly",
		"--label", envLabel + "=" + r.Env, "--label", taskLabel + "=" + RelayTask,
		"--name", r.Name, r.Image, RelayBinary, RelayFlag, strconv.Itoa(r.Port), strconv.Itoa(r.Beat)}, r.watch())
}

// watch is the relay's last words for TargetPID, none without it.
func (r Relay) watch() []string {
	if r.TargetPID == 0 {
		return nil
	}
	return []string{strconv.Itoa(r.TargetPID), r.TargetStart}
}

// RelayPort reads a port, 1 to 65535, written plainly (plainInt).
func RelayPort(word string) (int, bool) { return plainInt(word, 1, 65535) }

// RelayArgs reads a relay's port and beat, each in its range: the relay refuses the same.
func RelayArgs(port, beat string) (int, int, bool) {
	p, okP := RelayPort(port)
	b, okB := plainInt(beat, 1, RelayMaxBeat)
	return p, b, okP && okB
}

// plainInt reads word as a number from lo to hi, written plainly (no sign, no leading zero),
// as devopsy writes it: the door compares the line it rebuilds with the caller's word for word.
func plainInt(word string, lo, hi int) (int, bool) {
	n, err := strconv.Atoi(word)
	return n, err == nil && n >= lo && n <= hi && strconv.Itoa(n) == word
}

// isRelay says whether a docker run asks for a relay: its command is the relay's.
func isRelay(args []string) bool {
	return slices.Contains(args, RelayFlag)
}

// decideRelay takes a relay exactly as devopsy writes it (Relay.Run, read back from its own
// words), then writes its own line from the door's values: the target's full id, read again,
// a container the door made for this user with compose's service label, under the compose
// name the relay is labelled with; the uid that environment's claim gives (Policy.EnvUID),
// which the caller's must be; devopsy's binary as the door knows it (Known.Devopsy); and the
// door's own label. No mount, network, user or command of the caller's goes through.
func decideRelay(args []string, p Policy, d Daemon, known Known) (*Action, error) {
	bad := func(what string) (*Action, error) {
		return nil, refuse("docker run: a forward's relay: %s", what)
	}
	// Its words at their places in Relay.Run, past "run".
	if len(args) != 28 {
		return bad("not devopsy's own line")
	}
	target, _ := strings.CutPrefix(args[5], "container:")
	env, _ := strings.CutPrefix(args[18], envLabel+"=")
	uid, _, _ := strings.Cut(args[14], ":")
	n, err := strconv.ParseUint(uid, 10, 32)
	if err != nil {
		return bad("its user " + args[14])
	}
	port, beat, ok := RelayArgs(args[26], args[27])
	if !ok {
		return bad("its port and beat " + args[26] + " " + args[27])
	}
	asked := Relay{Target: target, UID: uint32(n), Devopsy: known.Devopsy, Env: env, Name: args[22], Port: port, Beat: beat, Image: known.Image}
	if !slices.Equal(args, asked.Run()[1:]) {
		return bad("not devopsy's own line, or devopsy's binary not at " + known.Devopsy)
	}
	if !p.OwnName(env) {
		return bad("another's environment " + env)
	}
	if !p.OwnContainerName(asked.Name) {
		return bad("another's name " + asked.Name)
	}
	// The target as a release's listing is read: a container the door made for this user,
	// of a compose service, under env.
	id := ""
	for svc, ids := range p.ServiceContainers(d, []string{target}, env) {
		if svc != "" && len(ids) == 1 {
			id = ids[0]
		}
	}
	if id == "" {
		return bad("no service's container of " + env + ": " + target)
	}
	want, ok := uint32(0), false
	if p.EnvUID != nil {
		want, ok = p.EnvUID(env)
	}
	if !ok || want != asked.UID {
		return bad("a user not " + env + "'s: " + args[14])
	}
	r := asked
	r.Target = id
	line := r.Run()
	// The door's own label, before the image as every option.
	at := slices.Index(line, known.Image)
	line = slices.Insert(line, at, "--label", DoorLabel+"="+p.User)
	return &Action{Docker: line, Class: activity.DoorRelay, Names: []string{env}}, nil
}
