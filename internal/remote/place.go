package remote

import (
	"fmt"
	"os"
	"strings"

	"github.com/compose-spec/compose-go/v2/dotenv"
)

// ImportedMarker starts the imported lines in a release's TargetEnvFile: above it are
// devopsy's own lines and the config's, below it what the release's imports brought.
const ImportedMarker = "# Imported at release (devopsy.import labels)."

// ReleasePlace is what devopsy wrote of a release into its TargetEnvFile: where it runs (its
// compose name, project, instance, environment and address, of TargetWhereLines) and the
// commit released (TargetCommitLine), each "" where the file has no such line.
type ReleasePlace struct {
	ComposeName, Project, Instance, Environment string
	// Address is its DEVOPSY_TARGET where that is an address (IsAddress), else "": the
	// file of an imported snapshot is anyone's, and an address is offered in commands.
	Address string
	Commit  string
}

// PlaceIn reads a release's place from its TargetEnvFile's text, targetEnv: the one reader
// of devopsy's own lines there, above ImportedMarker, so a line an import brought is never
// taken for one of them.
func PlaceIn(targetEnv string) (ReleasePlace, error) {
	own, _, _ := strings.Cut(targetEnv, ImportedMarker)
	vars, err := dotenv.UnmarshalWithLookup(own, nil)
	if err != nil {
		return ReleasePlace{}, err
	}
	p := ReleasePlace{ComposeName: vars["COMPOSE_PROJECT_NAME"], Project: vars["DEVOPSY_PROJECT"], Instance: vars["DEVOPSY_INSTANCE"], Environment: vars["DEVOPSY_ENVIRONMENT"], Commit: vars[TargetCommitLine]}
	if a := vars["DEVOPSY_TARGET"]; IsAddress(a) {
		p.Address = a
	}
	return p, nil
}

// OwnAddress is the place's address where it names the place's own instance and
// environment, else "": the lines are a config's env's to set, and an imported snapshot's
// anyone's, so an address may be another environment's than the one its names give, and
// said beside them it would name that one.
func (p ReleasePlace) OwnAddress() string {
	a, err := parseAddress(p.Address)
	if p.Address == "" || err != nil || a.instance != p.Instance || a.env != p.Environment {
		return ""
	}
	return p.Address
}

// ReleasePlaceOf is PlaceIn for the release the project at projectDir (its .devopsy/) is in,
// from the release's own file (TargetEnvFile), file, never from the environment, which a
// session opened elsewhere set. It fails outside a release and for a file that does not read.
func ReleasePlaceOf(projectDir string) (place ReleasePlace, file string, err error) {
	file = ReleaseFile(projectDir, TargetEnvFile)
	if file == "" {
		return place, "", fmt.Errorf("%s is not a release's", projectDir)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return place, file, err
	}
	if place, err = PlaceIn(string(data)); err != nil {
		return place, file, fmt.Errorf("%s: %w", file, err)
	}
	return place, file, nil
}
