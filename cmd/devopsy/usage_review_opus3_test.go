package main

import (
	"testing"
)

// Review round 3 (opus3): the exit of an address the project lacks hangs on whether the
// address also reads as a server, not on what failed. The same typo of an environment's name
// exits 2 bare (@prd, which reads as a server named alone) and 1 with its server (@<server>:prd),
// though c12bbe6 says an environment the project lacks exits 1 "whether or not the address
// reads as a server". Outside a project, an alias's name that is not configured exits 2 when it
// holds a . or _ (it fails the environment's grammar, said as an environment's) and 1 without.
func TestReviewOpus3AddressExitByWhatFailed(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	_, bare := s.run(nil, "@prd", "--releases")
	_, served := s.run(nil, "@devopsy@one:prd", "--releases")
	if bare != served {
		t.Errorf("an environment the project lacks: @prd exits %d, @devopsy@one:prd exits %d", bare, served)
	}
	dir := t.TempDir()
	_, dotted := runDevopsy(t, dir, nil, "@shop.prd", "--releases")
	_, plain := runDevopsy(t, dir, nil, "@shopprd", "--releases")
	if dotted != plain {
		t.Errorf("an alias that is not configured, outside a project: @shop.prd exits %d, @shopprd exits %d", dotted, plain)
	}
}
