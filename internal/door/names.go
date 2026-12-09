package door

import (
	"path/filepath"
	"strconv"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/uids"
)

// A project user is one project's, and every name of what is the user's comes from that
// project, here alone: the user (UserOf), its builder and the builder's network, its logins
// and its record of claimed images. A name computed twice, from the user in one place and the
// project in another, drifts apart (a key's removal then misses the builder whose caches it
// is to drop), so an entry whose user is not its project's is refused where it is read.

// UserOf is a project's user: devopsy-<project>, the name sudo's rules and sshd's Match know it
// by, through its group.
func UserOf(project string) string { return "devopsy-" + project }

// ProjectOfUser is the project a user's name is of ("" when it is no project user's name), the
// inverse of UserOf.
func ProjectOfUser(user string) string {
	project, ok := strings.CutPrefix(user, UserOf(""))
	if !ok {
		return ""
	}
	return project
}

// IsProjectUser says whether a login is a project user's by its name alone, devopsy-<project>
// with a project's name (uids.NameRe), whatever project is at hand: a deploy user so named is
// taken for one, those names being devopsy's own.
func IsProjectUser(login string) bool {
	project := ProjectOfUser(login)
	return project != "" && uids.NameRe.MatchString(project)
}

// BuilderOf is a project's BuildKit builder, made at its first build.
func BuilderOf(project string) string { return UserOf(project) }

// BuilderNetworkOf is a project's builder's network, its own.
func BuilderNetworkOf(project string) string { return BuilderOf(project) + "-build" }

// BuilderContainerOf is the container buildx runs a project's builder in, its one node's
// (buildx_buildkit_<node>, the node <builder>0).
func BuilderContainerOf(project string) string { return "buildx_buildkit_" + BuilderOf(project) + "0" }

// BuilderStateOf is the volume a project's builder keeps its cache in.
func BuilderStateOf(project string) string { return BuilderContainerOf(project) + "_state" }

// BuildxConfigOf is the project users' builders' BUILDX_CONFIG in space: their settings and
// the builders' records, apart from the deploy user's own.
func BuildxConfigOf(space string) string { return filepath.Join(space, "buildx") }

// BuildersLocksOf is the directory of the builders' locks in space, the deploy user's alone,
// apart from BuildxConfigOf, whose files are buildx's.
func BuildersLocksOf(space string) string { return filepath.Join(space, "builders") }

// BuilderLockOf is a project's builder's lock in space: shared by each build and --gc's use,
// exclusive for a stop or a remake.
func BuilderLockOf(space, project string) string {
	return filepath.Join(BuildersLocksOf(space), UserOf(project)+".lock")
}

// BuilderIdleLockOf is the lock a project's one stopper holds in space: with a dot, which no
// project's name has, so it is never another project's builder's lock.
func BuilderIdleLockOf(space, project string) string {
	return filepath.Join(BuildersLocksOf(space), UserOf(project)+".idle.lock")
}

// LoginsDirOf is the directory of a project's registry logins in space, the door's copy of
// their auths.
func LoginsDirOf(space, project string) string { return filepath.Join(space, "logins", project) }

// ImagesFileOf is a project's record of claimed images in space, by its user's name.
func ImagesFileOf(space, project string) string {
	return filepath.Join(space, "images", UserOf(project))
}

// EntryFileOf is a project's user's entry in doorDir (the deploy user's door directory), a file
// of its own beside the config, merged into door: users:.
func EntryFileOf(doorDir, project string) string {
	return filepath.Join(doorDir, "users", UserOf(project)+".yaml")
}

// ProjectIDFileOf is a project's user's id in doorDir, apart from its entry and its keys: a
// plain --project-users remove and a key's removal touch neither it nor its directory, and a
// destroy's last step removes it.
func ProjectIDFileOf(doorDir, project string) string {
	return filepath.Join(doorDir, "ids", UserOf(project))
}

// LiveUsersOf is the list of the live project users in doorDir, a "<user> <project> <id>"
// line each, which the door passes to its vets.
func LiveUsersOf(doorDir string) string { return filepath.Join(doorDir, "live-users") }

// ProjectIDLen is how long a project's id is: 8 random bytes in lowercase hex.
const ProjectIDLen = 16

// ValidProjectID says whether id has a project id's form: ProjectIDLen lowercase hex digits.
func ValidProjectID(id string) bool {
	if len(id) != ProjectIDLen {
		return false
	}
	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// GenerationsDirOf is where the door keeps its projects' generations of starts in doorDir, a
// directory per project (GenerationsOf), which neither a plain remove nor a key's removal
// touches: the door's to write, a vet's to read (internals/door.md).
func GenerationsDirOf(doorDir string) string { return filepath.Join(doorDir, "generations") }

// GenerationsOf is a project's generations in doorDir: its counter (GenerationCounterOf), its
// mutex (GenerationMutexOf) and a lock file per number (GenerationLockOf).
func GenerationsOf(doorDir, project string) string {
	return filepath.Join(GenerationsDirOf(doorDir), project)
}

// GenerationCounterOf is a project's counter: its current generation, a decimal number, 0 while
// the file is missing.
func GenerationCounterOf(doorDir, project string) string {
	return filepath.Join(GenerationsOf(doorDir, project), "counter")
}

// GenerationMutexOf is the lock under which a project's counter is read or raised and its lock
// files probed or swept.
func GenerationMutexOf(doorDir, project string) string {
	return filepath.Join(GenerationsOf(doorDir, project), "lock")
}

// GenerationLockOf is the lock file of a project's generation n, which every start of it begun
// while the counter was n holds shared.
func GenerationLockOf(doorDir, project string, n uint64) string {
	return filepath.Join(GenerationsOf(doorDir, project), strconv.FormatUint(n, 10))
}
