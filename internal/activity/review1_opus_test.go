package activity

import "testing"

// An env is an environment's directory form, <project>/[<instance>/]<environment>, or a level's,
// <project>/ or <project>/<instance>/: a project's name alone is neither, and a claim of it is
// refused whole, as one off the form is (claimedEnv).
//
// Bug, review 1: EnvForm splits after trimming a final slash and takes one part, so "shop" is of
// the form, and a project user's claim with env "shop" is written, of no environment and no level,
// for any kind (levelKinds or not).
func TestReview1OpusAProjectsNameAloneIsNoEnv(t *testing.T) {
	t.Parallel()
	if EnvForm("shop") {
		t.Error(`EnvForm("shop") takes a project's name alone`)
	}
	for _, ask := range []Line{
		{Kind: KindRelease, Phase: PhaseStart, Env: "shop"},
		{Kind: KindVarsSet, Phase: PhaseEnd, Result: ResultOK, Env: "shop"},
	} {
		if l, err := Claimed(ask, "shop"); err == nil {
			t.Errorf("a %s claimed of env %q", ask.Kind, l.Env)
		}
	}
}
