package main

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"syscall"

	"github.com/hanoii/devopsy-cli/internal/door"
)

// A project user's builder: started, kept and stopped by the door.

// builder is what a build's environment needs to run on this project's own BuildKit,
// made at its first build: on one builder, cache mounts are shared across projects by
// their id, so one project's build would fill a cache another's trusts. Its settings are
// the door's (BUILDX_CONFIG), apart from the directory of logins a build gets. Read once
// per request.
func (s *doorSide) builder() ([]string, error) {
	return s.builderEnv.get(s.ensureBuilder)
}

// ensureBuilder makes the project's builder when it is not there as it should be (builder).
func (s *doorSide) ensureBuilder() ([]string, error) {
	name := door.BuilderOf(s.policy.Project)
	// Its network is its own: on Docker's default bridge, which every container shares, a
	// build step is a member of it, and reaches another project's builder and what its build
	// listens on.
	network := door.BuilderNetworkOf(s.policy.Project)
	// No git of the deploy user's in a context a project user wrote: buildx's client asks git
	// about the context it builds, and a sealed copy is the deploy user's own, so git trusts
	// the repository config the project user put in it, which can name a program (a promisor
	// remote's uploadpack) git then runs as the deploy user, Docker's socket in hand.
	b := []string{"BUILDX_CONFIG=" + door.BuildxConfigOf(s.policy.Space), "BUILDX_BUILDER=" + name, "BUILDX_GIT_INFO=false", "BUILDX_GIT_LABELS=false"}
	// The server's proxy for the clients this runs on the host: imagetools' reads and copies, and
	// a build's tokens, which BuildKit asks its client for.
	b = append(b, s.proxy.env()...)
	env := builderEnv(s.env, s.policy.Space)
	// Every docker call here is quiet, its words in the refusal alone: a look whose failure is an
	// answer, or a make another use won (a lost race), says nothing, as its words would read as
	// a failure of the build.
	probe := func(args ...string) ([]byte, error) {
		c := s.docker(args...)
		c.Env = env
		return c.Output()
	}
	// right says whether the builder is there, by buildx's record of it (a look that fails is an
	// error, never a builder gone), and as devopsy makes it (madeRight), its restart policy its
	// container's own, never buildx's words for it.
	right := func() (there, ok bool, err error) {
		if there, err = builderRecorded(s.policy.Space, s.policy.Project); err != nil || !there {
			return false, false, err
		}
		out, err := probe("buildx", "inspect", name)
		if err != nil {
			return true, false, dockerFailed("docker buildx inspect", err)
		}
		policy, booted := builderContainer(probe, s.policy.Project)
		made, err := readBuilder(s.policy.Space, s.policy.Project)
		if err != nil {
			return true, false, err
		}
		return true, madeRight(string(out), network, policy, booted, made, s.proxy.driverOpts()), nil
	}
	// Its network, made again when a prune took it, and its container on it (builderBootable).
	network_ := func() error {
		if err := builderBootable(probe, s.policy.Space, s.policy.Project, s.builderTiming()); err != nil {
			return fmt.Errorf("refused: %s's builder cannot boot: %w", s.policy.Project, err)
		}
		return nil
	}
	// create records the builder, quiet (a lost race says nothing), its network made after, at
	// its boot's look (network_).
	create := func() error {
		config, err := builderConfig(s.policy.Space)
		if err != nil {
			return fmt.Errorf("could not be made: %w", err)
		}
		// buildx copies it into its record.
		file, err := tempFile(config)
		if err != nil {
			return fmt.Errorf("could not be made: %w", err)
		}
		defer os.Remove(file)
		err = madeOrThere(func() ([]byte, error) {
			// BuildKit pulls a build's images itself, by its container's own proxy.
			return probe(append([]string{"buildx", "create", "--name", name, "--driver", "docker-container", "--driver-opt", "network=" + network, "--driver-opt", "restart-policy=no", "--buildkitd-config", file}, s.proxy.driverArgs()...)...)
		}, func() bool {
			_, ok, _ := right()
			return ok
		})
		if err != nil {
			return fmt.Errorf("could not be made: %w", dockerFailed("docker buildx create", err))
		}
		return nil
	}
	there, ok, err := right()
	if err != nil {
		return nil, fmt.Errorf("refused: %s's builder does not read: %w", s.policy.Project, err)
	}
	switch {
	case ok:
	case there || leftoverThere(probe, s.policy.Project):
		// Made otherwise (on the default bridge, restarted by Docker, with another proxy, with
		// no resolver named), or a container and cache of its name left with no builder (a boot
		// racing a key's removal), which a builder made anew would take, a removed key's cache
		// with them: removed and made again (repairUnder), so that no build boots or runs on it
		// meanwhile.
		// Its refusal says which step stopped it: the wait (it stays as it is), a look (it does
		// not read), the removal (it stays) or the make (it is gone).
		err := repairUnder(s.policy.Space, s.policy.Project, s.builderTiming(), func() (bool, error) {
			_, ok, err := right()
			if err != nil {
				return false, fmt.Errorf("does not read: %w", err)
			}
			return ok, nil
		}, func() error {
			if err := dropBuilder(probe, s.policy.Space, s.policy.Project); err != nil {
				return fmt.Errorf("is not as devopsy makes it, and could not be removed: %w", err)
			}
			return create()
		})
		var waited waitEnded
		if errors.As(err, &waited) {
			return nil, fmt.Errorf("refused: %s's builder is not as devopsy makes it, and stays: %w", s.policy.Project, err)
		}
		if err != nil {
			return nil, fmt.Errorf("refused: %s's builder %w", s.policy.Project, err)
		}
	default:
		if err := create(); err != nil {
			return nil, fmt.Errorf("refused: %s's builder %w", s.policy.Project, err)
		}
	}
	return b, network_()
}

var composeProfile = regexp.MustCompile(`^(\*|[a-zA-Z0-9][a-zA-Z0-9_.-]*)$`)

// tempFile is a file of its own holding data, its caller's to remove.
func tempFile(data []byte) (string, error) {
	f, err := os.CreateTemp("", "devopsy-door-*")
	if err != nil {
		return "", err
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// unlinkedFile is a descriptor that survives exec on a file with no name.
func unlinkedFile(data []byte) (int, error) {
	f, err := os.CreateTemp("", "devopsy-door-*")
	if err != nil {
		return 0, err
	}
	defer f.Close()
	if err := os.Remove(f.Name()); err != nil {
		return 0, err
	}
	if _, err := f.Write(data); err != nil {
		return 0, err
	}
	fd, err := syscall.Dup(int(f.Fd()))
	if err != nil {
		return 0, err
	}
	return fd, nil
}
