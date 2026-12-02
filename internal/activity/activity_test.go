package activity

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestEncode keeps a line's form: its keys in a fixed order, the time first, empty fields
// left out, its words from its kind's, and a kind not in the registry refused.
func TestEncode(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 1, 14, 2, 11, 412_000_000, time.UTC)
	b, err := Encode(Line{Op: "1764597611.3fa2c1", Kind: KindUpgrade, Phase: PhaseEnd, Result: ResultOK, V: "v0.80.0", Was: "v0.79.1", User: "devopsy", Msg: "ignored"}, now, MaxLine)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"t":"2026-12-01T14:02:11.412Z","op":"1764597611.3fa2c1","kind":"upgrade","phase":"end","result":"ok","v":"v0.80.0","was":"v0.79.1","user":"devopsy","msg":"devopsy upgraded from v0.79.1 to v0.80.0"}` + "\n"
	if string(b) != want {
		t.Errorf("got\n%s\nwant\n%s", b, want)
	}
	if _, err := Encode(Line{Kind: "nothing", Phase: PhaseEnd}, now, MaxLine); err == nil {
		t.Error("a kind not in the registry was encoded")
	}
}

// TestEncodeCaps keeps a line within its cap: its words cut first, said in them, then its
// list counted instead of named.
func TestEncodeCaps(t *testing.T) {
	t.Parallel()
	now := time.Now()
	var names []string
	for i := range 30 {
		names = append(names, fmt.Sprintf("item-%02d-%s", i, strings.Repeat("x", 40)))
	}
	l := Line{Kind: KindServerSetup, Phase: PhaseEnd, Result: ResultOK}
	l.SetChanged(names)
	if len(l.Changed) != MaxList || l.More != 10 {
		t.Fatalf("a list of 30 kept %d and counted %d more", len(l.Changed), l.More)
	}
	full, err := Encode(l, now, MaxLine)
	if err != nil {
		t.Fatal(err)
	}
	for _, max := range []int{len(full) - 1, 400} {
		b, err := Encode(l, now, max)
		if err != nil {
			t.Fatalf("cap %d: %v", max, err)
		}
		if len(b) > max {
			t.Errorf("cap %d: a line of %d bytes", max, len(b))
		}
		var got Line
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatal(err)
		}
		if got.Msg != cutWords {
			t.Errorf("cap %d: words %q, not said cut", max, got.Msg)
		}
		if max == 400 && (len(got.Changed) != 0 || got.More != 30) {
			t.Errorf("cap 400: kept %d names and %d more, want none and 30", len(got.Changed), got.More)
		}
	}
	if _, err := Encode(l, now, 20); err == nil {
		t.Error("a line over its cap with nothing left to cut was encoded")
	}
}

// TestAppendAtOnce keeps lines of writers at once whole: none lost, none split.
func TestAppendAtOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	g := Log{Path: filepath.Join(dir, "activity.log"), Unwritten: filepath.Join(dir, "unwritten")}
	if err := os.WriteFile(g.Path, nil, 0o640); err != nil {
		t.Fatal(err)
	}
	const writers, each = 8, 50
	var wg sync.WaitGroup
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range each {
				g.Append(Line{Op: fmt.Sprintf("%d.%06x", w, i), Kind: KindServerSetup, Phase: PhaseEnd, Result: ResultOK})
			}
		}()
	}
	wg.Wait()
	r, err := ReadSince(g.Path, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, e := range r.Entries {
		if !e.Parsed {
			t.Fatalf("a line that does not parse: %q", e.Raw)
		}
		seen[e.Line.Op] = true
	}
	if len(r.Entries) != writers*each || len(seen) != writers*each {
		t.Errorf("%d lines, %d ops, want %d", len(r.Entries), len(seen), writers*each)
	}
	if _, err := os.Stat(g.Unwritten); err == nil {
		t.Error("lines the log took were counted as unwritten")
	}
}

// TestAppendUnwritten keeps what the writer counts: a log whose directory is gone, at once,
// with no wait for logrotate's create; a log missing in its directory, after that wait; and
// the count goes once a line goes through.
func TestAppendUnwritten(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	line := Line{Kind: KindServerSetup, Phase: PhaseEnd, Result: ResultOK}
	none := Log{Path: filepath.Join(dir, "none", "activity.log"), Unwritten: filepath.Join(dir, "unwritten")}
	start := time.Now()
	none.Append(line)
	if UnwrittenCount(none.Unwritten) != 1 || time.Since(start) >= reopenWait {
		t.Errorf("a line with no log's directory: %d counted in %v", UnwrittenCount(none.Unwritten), time.Since(start))
	}
	if err := os.Remove(none.Unwritten); err != nil {
		t.Fatal(err)
	}
	g := Log{Path: filepath.Join(dir, "activity.log"), Unwritten: none.Unwritten}
	start = time.Now()
	g.Append(line)
	g.Append(line)
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("two lines with no log took %v", took)
	}
	if _, err := os.Stat(g.Path); err == nil {
		t.Fatal("the writer made the log")
	}
	if n := UnwrittenCount(g.Unwritten); n != 2 {
		t.Errorf("%d lines counted, want 2", n)
	}
	if err := os.WriteFile(g.Path, nil, 0o640); err != nil {
		t.Fatal(err)
	}
	g.Append(line)
	if n := UnwrittenCount(g.Unwritten); n != 0 {
		t.Errorf("%d lines still counted once one went through", n)
	}
}

// TestReadSince reads the log and its rotated files oldest first, a compressed one included,
// skips what is older than since, and lists a rotated file it cannot read.
func TestReadSince(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "activity.log")
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	line := func(day int) string {
		b, err := Encode(Line{T: Time(base.AddDate(0, 0, day)), Op: fmt.Sprintf("%d.000000", day), Kind: KindServerSetup, Phase: PhaseEnd, Result: ResultOK}, base, MaxLine)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	var gz bytes.Buffer
	z := gzip.NewWriter(&gz)
	z.Write([]byte(line(1) + line(2)))
	z.Close()
	// Each file last written on its last line's day, as logrotate leaves them; a file of
	// day 0 is never opened.
	files := []struct {
		name, text string
		day        int
	}{
		{path + ".4.gz", "not gzip, never opened", 0},
		{path + ".3.gz", "not gzip", 5},
		{path + ".2.gz", gz.String(), 2},
		{path + ".1", line(3) + "not json\n", 3},
		{path, line(4), 4},
	}
	for _, f := range files {
		if err := os.WriteFile(f.name, []byte(f.text), 0o640); err != nil {
			t.Fatal(err)
		}
		day := base.AddDate(0, 0, f.day)
		if err := os.Chtimes(f.name, day, day); err != nil {
			t.Fatal(err)
		}
	}
	r, err := ReadSince(path, base.AddDate(0, 0, 2))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range r.Entries {
		got = append(got, e.Line.Op)
		if !e.Parsed {
			got[len(got)-1] = "raw:" + e.Raw
		}
	}
	want := "2.000000 3.000000 raw:not json 4.000000"
	if strings.Join(got, " ") != want {
		t.Errorf("read %q, want %q", strings.Join(got, " "), want)
	}
	if len(r.Unread) != 1 || r.Unread[0] != path+".3.gz" {
		t.Errorf("unread %v, want the one that is no gzip", r.Unread)
	}
	if _, err := ReadSince(filepath.Join(dir, "none.log"), base); err == nil {
		t.Error("no log read as an empty one")
	}
}

// docs/activity.md's table of kinds lists every kind of the registry, and no other: a kind
// written and never documented, or documented and never written, is caught here.
func TestKindsDocumented(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("../../docs/activity.md")
	if err != nil {
		t.Fatal(err)
	}
	_, table, _ := strings.Cut(string(data), "\n## Kinds\n")
	table, _, _ = strings.Cut(table, "\n## ")
	listed := map[string]bool{}
	for _, line := range strings.Split(table, "\n") {
		if cells := strings.Split(line, "|"); len(cells) > 3 {
			if name := strings.Trim(strings.TrimSpace(cells[1]), "`"); name != "Kind" && !strings.HasPrefix(name, "-") {
				listed[name] = true
			}
		}
	}
	for _, k := range Kinds {
		if !listed[k.Name] {
			t.Errorf("docs/activity.md lists no %s", k.Name)
		}
		delete(listed, k.Name)
	}
	for name := range listed {
		t.Errorf("docs/activity.md lists %s, which the registry has not", name)
	}
}
