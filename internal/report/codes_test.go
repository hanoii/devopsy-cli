package report

import (
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The registry's codes are each W and four digits, none sharing a number or a description, and
// docs/codes.md lists exactly them, each with the description the message prints: an admin
// told a code finds it there.
func TestCodes(t *testing.T) {
	t.Parallel()
	shape := regexp.MustCompile(`^W[0-9]{4}$`)
	ids, descs := map[string]bool{}, map[string]bool{}
	for _, c := range Codes {
		if !shape.MatchString(c.ID) || ids[c.ID] || descs[c.Desc] || c.Desc == "" {
			t.Errorf("%+v: not W and four digits, or its number or description another's", c)
		}
		ids[c.ID], descs[c.Desc] = true, true
	}
	data, err := os.ReadFile("../../docs/codes.md")
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		cells := strings.Split(line, "|")
		if len(cells) > 3 && shape.MatchString(strings.TrimSpace(cells[1])) {
			listed[strings.TrimSpace(cells[1])] = strings.TrimSpace(cells[2])
		}
	}
	for _, c := range Codes {
		if listed[c.ID] != c.Desc {
			t.Errorf("docs/codes.md lists %s as %q, the registry %q", c.ID, listed[c.ID], c.Desc)
		}
		delete(listed, c.ID)
	}
	for id := range listed {
		t.Errorf("docs/codes.md lists %s, which the registry lacks", id)
	}
}

// A coded message reads the same first line for every reader, and a reader who can only pass
// it on gets the code again and no way out.
func TestCodedMessages(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	l := New(&b, false, 0)
	l.SayForAdmin(WarnLevel, FirewallNotLoaded)
	l.SayCode(WarnLevel, FirewallNotLoaded, nil, Fix("", "devopsy @vm1: --server-setup"))
	want := "devopsy: warning: W0001: the server's firewall is not loaded as devopsy loads it\n" +
		"devopsy: | report W0001 to the server's admin\n" +
		"devopsy: warning: W0001: the server's firewall is not loaded as devopsy loads it\n" +
		"devopsy: | to fix it:\n" +
		"devopsy: | $ devopsy @vm1: --server-setup\n"
	if b.String() != want {
		t.Errorf("%q, want %q", b.String(), want)
	}
}

// Each code a message for the admin says is told to OnCode before it is said, at any level, once
// per message: SayCode's, SayForAdmin's and the first Failure's in a chain said whole (SayErr),
// never one a message only words (Words). A copy of the Logger keeps it.
func TestOnCode(t *testing.T) {
	t.Parallel()
	var told []string
	l := New(io.Discard, false, 0)
	l.OnCode = func(c Code) { told = append(told, c.ID) }
	l.SayCode(WarnLevel, FirewallNotLoaded, nil)
	l.SayForAdmin(ErrorLevel, SpaceUnguarded)
	inner := &Failure{Msg: NotDeployUser.Msg(), Code: NotDeployUser}
	outer := &Failure{Msg: DeployUserUnread.Msg(), Code: DeployUserUnread, Err: inner}
	l.WithMask(strings.ToUpper).SayErr(DebugLevel, fmt.Errorf("x: %w", outer))
	_ = l.Words(inner)
	l.SayErr(ErrorLevel, errors.New("no code"))
	if want := []string{"W0001", "W0002", "W0010"}; !slices.Equal(told, want) {
		t.Errorf("told %v, want %v", told, want)
	}
}
