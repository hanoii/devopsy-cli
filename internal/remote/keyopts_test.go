package remote

import (
	"strings"
	"testing"
	"time"
)

// A key's line lets someone in when sshd takes it now (NoWayIn): its type, its options as
// sshauthopt_parse reads them (a closed list of names in any case, no- forms, values only in
// quotes, each value checked as sshd checks it) and its expiry-time by the server's clock. A
// line sshd refuses is no way in, and says why.
func TestNoWayIn(t *testing.T) {
	t.Parallel()
	now := Clock{Local: "20261217120000", UTC: "20261217170000"}
	for opts, refused := range map[string]bool{
		"":                false,
		"restrict":        false,
		"RESTRICT,No-Pty": false,
		"restrict,":       false,
		",restrict,,pty":  false,
		`command="a \"b\", c",from="10.0.0.0/8,!10.1.0.0/16"`:                                                                        false,
		`restrict,command="x",no-port-forwarding,no-agent-forwarding,no-X11-forwarding,no-user-rc,touch-required,no-verify-required`: false,
		`environment="A_1=x y"`: false,
		`permitopen="host:22",permitopen="[::1]:*",permitlisten="8080"`: false,
		`permitlisten="localhost:+80"`:                                  false,
		`tunnel="any",tunnel="0"`:                                       false,
		`cert-authority,principals="a,b"`:                               false,
		`expiry-time="20991231"`:                                        false,
		`expiry-time="20261217120000"`:                                  false,
		`expiry-time="202612171659z"`:                                   true,
		`expiry-time="20261217170000UTC"`:                               false,
		`expiry-time="20261217115959"`:                                  true,
		`expiry-time="20991231",expiry-time="20200101"`:                 true,
		"restricted":              true,
		"foo":                     true,
		"restrict=yes":            true,
		"no-restrict":             true,
		"ptyx":                    true,
		"command=x":               true,
		`command="a",command="b"`: true,
		`principals="a"`:          true,
		`expiry-time="2026"`:      true,
		`expiry-time="20261301"`:  true,
		`expiry-time="19691231"`:  true,
		`expiry-time="2026 101"`:  true,
		`environment="1=x"`:       false,
		`environment="A-B=x"`:     true,
		`environment="NOVALUE"`:   true,
		`permitopen="host"`:       true,
		`permitopen="host:0"`:     true,
		`permitopen="host:65536"`: true,
		`permitopen="host:ssh"`:   true,
		`permitopen="[::1]22"`:    true,
		`tunnel="x"`:              true,
		`tunnel="2147483646"`:     true,
		`from="a",x`:              true,
	} {
		k := AuthorizedKey{Options: opts, Type: "ssh-ed25519", Blob: testEd}
		if why := k.NoWayIn(now); (why != "") != refused {
			t.Errorf("%s: NoWayIn %q, refused %v", opts, why, refused)
		}
	}
	// The type alone: a certificate, an ssh-dss key.
	for _, typ := range []string{"ssh-ed25519-cert-v01@openssh.com", "ssh-dss"} {
		if (AuthorizedKey{Type: typ}).NoWayIn(now) == "" {
			t.Errorf("%s lets someone in", typ)
		}
	}
	// The zero Clock judges no expiry: an add's own check, before the server judges it.
	if why := (AuthorizedKey{Type: "ssh-ed25519", Options: `expiry-time="20200101"`}).NoWayIn(Clock{}); why != "" {
		t.Errorf("an expiry judged with no clock: %s", why)
	}
	// What a refusal names: the option sshd does not know, the expiry that passed.
	if why := (AuthorizedKey{Type: "ssh-ed25519", Options: `restricted,command="a,b"`}).NoWayIn(now); !strings.Contains(why, "restricted is not an option") {
		t.Errorf("a mistyped option: %s", why)
	}
	if why := (AuthorizedKey{Type: "ssh-ed25519", Options: `expiry-time="20200101"`}).NoWayIn(now); !strings.Contains(why, "20200101000000") {
		t.Errorf("an expiry that passed: %s", why)
	}
}

// A Clock read from a server's line is the server's wall clock and UTC, and ClockAt writes the
// same form: a line that is no clock is none.
func TestReadClock(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 17, 12, 30, 5, 0, time.FixedZone("x", -5*3600))
	if c := ClockAt(at); c != (Clock{Local: "20261217123005", UTC: "20261217173005"}) {
		t.Errorf("ClockAt: %+v", c)
	}
	if c, ok := readClock("20261217123005 20261217173005"); !ok || c.Local != "20261217123005" || c.UTC != "20261217173005" {
		t.Errorf("readClock: %+v %v", c, ok)
	}
	for _, line := range []string{"", "ssh-ed25519 AAAA", "2026121712300 20261217173005", "20261217123005"} {
		if _, ok := readClock(line); ok {
			t.Errorf("%q read as a clock", line)
		}
	}
}
