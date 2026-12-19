package main

import "testing"

// What a service brought back is when it is not up comes from one reading of its containers
// (downState), and the services not up are said each by what it is, those alike together, each
// name once (notUpError): a service still starting is never read as one that failed.
func TestServicesNotUpSaidByWhatEachIs(t *testing.T) {
	t.Parallel()
	entries := []psEntry{
		{Service: "db", State: "exited"},
		{Service: "files", State: "exited"},
		{Service: "app", State: "running", Health: "starting"},
		{Service: "web", State: "running", Health: "unhealthy"},
		{Service: "cache", State: "running", Health: "healthy"},
		{Service: "queue", State: "running"},
		{Service: "mail", State: "restarting"},
	}
	for service, want := range map[string]string{
		"db": "exited", "app": stateStarting, "web": "unhealthy", "cache": "", "queue": "", "mail": "restarting", "gone": stateNone,
	} {
		if got := downState(entries, service); got != want {
			t.Errorf("downState(%s) = %q, want %q", service, got, want)
		}
	}
	for _, c := range []struct {
		names []string
		state map[string]string
		want  string
	}{
		{[]string{"db"}, map[string]string{"db": "exited"}, "db exited after starting"},
		{[]string{"db", "files"}, map[string]string{"db": "exited", "files": "exited"}, "db and files exited after starting"},
		{[]string{"db", "web", "files"}, map[string]string{"db": "exited", "web": "unhealthy", "files": "exited"}, "db and files exited after starting, and web is unhealthy"},
		{[]string{"app"}, map[string]string{"app": stateTimedOut}, "app was not healthy within " + healthyTimeout.String()},
		{[]string{"app", "gone", "mail"}, map[string]string{"app": stateStarting, "gone": stateNone, "mail": "restarting"}, "app is still starting, gone has no container, and mail is restarting"},
	} {
		if got := (&notUpError{names: c.names, state: c.state}).Error(); got != c.want {
			t.Errorf("%v not up: %q, want %q", c.state, got, c.want)
		}
	}
}
