package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"text/template"

	"github.com/hanoii/devopsy-cli/internal/shutdown"
)

// inspected is a container as Docker's CLI holds it for an inspect's --format, the fields
// containerFormat reads, named and tagged as Docker's own type is (container.InspectResponse):
// the id is the field ID, Id only in its JSON, and a container with no healthcheck has no
// Health, the key left out of its JSON.
type inspected struct {
	ID    string `json:"Id"`
	State struct {
		Running bool
		Health  *inspectedHealth `json:",omitempty"`
	}
	HostConfig struct {
		RestartPolicy struct{ Name string }
	}
	Config struct{ Labels map[string]string }
}

type inspectedHealth struct{ Status string }

// dockerFormats is format run over c the way Docker's CLI runs an inspect's --format
// (docker/cli's inspect.TemplateInspector): against its typed object first and, when that
// fails (a name that is no field of it), against the object's raw JSON, where a key that is
// not there is an error, the one its stderr then says as "template parsing error".
func dockerFormats(format string, c inspected) (string, error) {
	tmpl, err := template.New("").Funcs(template.FuncMap{"json": func(v any) (string, error) {
		b, err := json.Marshal(v)
		return string(b), err
	}}).Parse(format)
	if err != nil {
		return "", err
	}
	var typed strings.Builder
	if err := tmpl.Execute(&typed, c); err == nil {
		return typed.String(), nil
	}
	data, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	var raw any
	if err := json.Unmarshal(data, &raw); err != nil {
		return "", err
	}
	var out strings.Builder
	if err := tmpl.Option("missingkey=error").Execute(&out, raw); err != nil {
		return "", fmt.Errorf("template parsing error: %w", err)
	}
	return out.String(), nil
}

// Review round 1 (Mythos), a bug: the step's inspect (containerFormat) asks for .Id, which is
// no field of the object Docker's CLI runs a format against (ID there, Id in its JSON only), so
// the CLI runs the whole format against the raw JSON instead, where a missing key is an error:
// a container with no healthcheck has no State.Health there, and docker inspect fails with
// "template parsing error ... map has no entry for key \"Health\"". On a server where any
// running container has no healthcheck the stop then reads no container and refuses, stopping
// nothing in order, and a start reads none of its record. Seen with Docker 29.8.2 by hand;
// "{{json .ID}}" reads both.
//
// The step reads a container with no healthcheck, and one with, as Docker's CLI runs its
// format.
func TestShutdownReadsAContainerWithNoHealthcheck(t *testing.T) {
	t.Parallel()
	plain := inspected{ID: "0a1b"}
	plain.State.Running = true
	plain.HostConfig.RestartPolicy.Name = "unless-stopped"
	plain.Config.Labels = map[string]string{"com.docker.compose.project": "app-prod", shutdown.PriorityLabel: "100"}
	checked := plain
	checked.ID = "0c2d"
	checked.State.Health = &inspectedHealth{Status: "starting"}
	for name, c := range map[string]struct {
		c      inspected
		health string
	}{"no healthcheck": {plain, ""}, "a healthcheck": {checked, "starting"}} {
		line, err := dockerFormats(containerFormat, c.c)
		if err != nil {
			t.Errorf("%s: docker inspect fails on the step's format: %v", name, err)
			continue
		}
		cs, err := parseShutdownContainers([]byte(line + "\n"))
		if err != nil || len(cs) != 1 {
			t.Errorf("%s: %q read as %+v (%v), want one container", name, line, cs, err)
			continue
		}
		if got := cs[0]; got.ID != c.c.ID || !got.Running || got.Restart != "unless-stopped" || got.Health != c.health || got.Project() != "app-prod" || got.Labels[shutdown.PriorityLabel] != "100" {
			t.Errorf("%s: read as %+v, want its id, running, unless-stopped, health %q and its labels", name, got, c.health)
		}
	}
}
