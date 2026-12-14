package remote

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

// A project user's own config is read by the deploy user's devopsy (SnapshotsRootIn, for
// what a destroy of that user lists), up to 1 MiB of it, a text its user wrote: the read,
// or its refusal, takes the time of a text that size whatever its shape.
//
// Bug (review round 4): a mapping of many keys is read in a time that grows with the square
// of its keys, since the decoder's check that no key is twice compares each key with every
// other, and maxYAMLNodes bounds nodes and the pairs merges read, never a mapping's width.
// 60,000 keys, 300 KB, take seconds, and the 180,000 that fit in 900 KB a minute and a half
// (measured on Linux, in a container): the time the bound on merges' reads was added for,
// by another shape under the same cap.
//
// Not parallel: it checks the time a read takes.
func TestSnapshotsRootInReadsAWideMappingInTime(t *testing.T) {
	var b strings.Builder
	b.WriteString("{")
	for i := range 60000 {
		b.WriteString(strconv.FormatInt(int64(i)+46656, 36))
		b.WriteString(",")
	}
	b.WriteString("}\n")
	start := time.Now()
	_, err := SnapshotsRootIn("config.yaml", []byte(b.String()), "/home/shop")
	if took := time.Since(start); took > time.Second {
		t.Errorf("a config of %d KB, one mapping of 60,000 keys, took %s to read (%v), want under a second, read or refused", b.Len()>>10, took.Round(time.Millisecond), err)
	}
}
