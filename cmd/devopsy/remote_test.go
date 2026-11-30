package main

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// A server named alone where an environment is needed gets its --server-info hint only when
// the name reaches a host: a login, a domain or an address in it, a host ssh's config names
// (ssh -G gives another hostname, in lowercase whatever was typed), or one the resolver
// finds; a typo of an environment's (@prd, @Prod) reaches none.
func TestServerResolves(t *testing.T) {
	t.Parallel()
	// ssh -G as OpenSSH answers it: a config's Host its HostName, any other name in lowercase.
	effective := func(name string) (map[string]string, error) {
		if name == "vm1" {
			return map[string]string{"hostname": "192.0.2.1"}, nil
		}
		low := []byte(name)
		for i, c := range low {
			if 'A' <= c && c <= 'Z' {
				low[i] = c + 'a' - 'A'
			}
		}
		return map[string]string{"hostname": string(low)}, nil
	}
	lookup := func(_ context.Context, name string) ([]string, error) {
		if name == "mail" {
			return []string{"192.0.2.2"}, nil
		}
		return nil, errors.New("no such host")
	}
	for name, want := range map[string]bool{"devopsy@vm9": true, "vm9.example.com": true, "vm1": true, "mail": true, "prd": false, "Prod": false} {
		if got := serverResolves(name, effective, lookup); got != want {
			t.Errorf("%s: %v, want %v", name, got, want)
		}
	}
}

// A server's stream that is no terminal (a dump into a file, typed at a terminal) lands as it
// was: it is painted only when color is forced (remote.ColorForced), never for stderr's colors.
func TestADumpIntoAFileAtATerminalLandsAsItWas(t *testing.T) {
	t.Parallel()
	path, err := exec.LookPath("script")
	if err != nil || runtime.GOOS != "linux" {
		t.Skip("needs util-linux's script")
	}
	s := newSyncSetup(t)
	const dump = "devopsy: error: a line of the dump\n Container shop-prod-db-1 Started\nplain\n"
	write(t, filepath.Join(s.dot, "commands", "dump"), "#!/bin/sh\n## Description: a dump on stdout\nprintf '%s' "+remote.Quote(dump)+"\n", 0o755)
	s.releaseProd(nil)
	file := filepath.Join(t.TempDir(), "dump")
	cmd := exec.Command(path, "-qec", remote.Quote(binary)+" @prod dump >"+remote.Quote(file), "/dev/null")
	cmd.Dir = s.project
	cmd.Env = append(append([]string{}, s.env...), "NO_COLOR=", "FORCE_COLOR=")
	cmd.Stdin = strings.NewReader("")
	out, _ := cmd.CombinedOutput()
	if got := readString(file); got != dump {
		t.Errorf("a dump into a file, typed at a terminal:\n%q\nwant:\n%q\nthe terminal: %q", got, dump, out)
	}
}
