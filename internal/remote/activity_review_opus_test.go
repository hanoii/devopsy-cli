package remote

import "testing"

// Review round 1 (Opus), bug: max_age's rounding up to whole days, (d + 24h - 1) / 24h,
// overflows for an age ParseAge takes near its top (106751d), so the config reads with no
// error and a negative MaxDays, which cmp.Or keeps and setup.LogrotateText writes as
// `maxage -106751` and `rotate -106751`.
func TestReviewOpusActivityMaxAgeNeverNegative(t *testing.T) {
	t.Parallel()
	f, err := parseConfigFile("config.yaml", []byte("activity:\n  max_age: 106751d\n"), true)
	if err == nil && (f.activity == nil || f.activity.MaxDays <= 0) {
		t.Errorf("max_age 106751d read with no error as %d days", f.activity.MaxDays)
	}
}
