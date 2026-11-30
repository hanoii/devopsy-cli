package main

import (
	"context"
	"errors"
	"testing"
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
