// Package shutdown is the model of a server's ordered stop at shutdown and its start after
// Docker's: the priority a project says by its label, read the same way by a release's check,
// the door and the step. Pure logic; it imports nothing of devopsy's.
//
// Rules: internals/server-setup.md.
package shutdown

import (
	"errors"
	"strconv"
)

// PriorityLabel is a project's place in its server's shutdown, on any of its services: the
// highest stops earlier and starts later, a project without it at 0.
const PriorityLabel = "devopsy.shutdown.priority"

// ParsePriority reads a priority, a whole number that fits 32 bits, signed.
func ParsePriority(v string) (int, error) {
	n, err := strconv.ParseInt(v, 10, 32)
	if err != nil {
		return 0, errors.New("a shutdown priority is a whole number (for example 100 or -10)")
	}
	return int(n), nil
}
