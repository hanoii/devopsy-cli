package remote

import (
	"strconv"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// activationKind is what an activation makes current. This file alone names the kinds: every
// other site that differs by kind answers for all of them through byKind.
type activationKind int

const (
	// kindRelease: new code, uploaded, made current.
	kindRelease activationKind = iota
	// kindRollback: the newest live release older than current, current again.
	kindRollback
	// kindRestore: a new release made from a snapshot's copy, its data with it.
	kindRestore
)

// releaseAnswer, rollbackAnswer and restoreAnswer are one kind's answer to a question every
// kind answers (byKind), each a type of its own: an answer given for another kind, given twice
// or left out does not compile.
type (
	releaseAnswer[T any]  struct{ v T }
	rollbackAnswer[T any] struct{ v T }
	restoreAnswer[T any]  struct{ v T }
)

// forRelease is a release's answer, forRollback a rollback's and forRestore a full restore's.
func forRelease[T any](v T) releaseAnswer[T]   { return releaseAnswer[T]{v} }
func forRollback[T any](v T) rollbackAnswer[T] { return rollbackAnswer[T]{v} }
func forRestore[T any](v T) restoreAnswer[T]   { return restoreAnswer[T]{v} }

// byKind is k's answer to a question every kind answers. All three answers are built and one
// is used, so an answer reads only what every kind has, or its own kind's data, whose zero
// value another kind's activation holds.
func byKind[T any](k activationKind, release releaseAnswer[T], rollback rollbackAnswer[T], restore restoreAnswer[T]) T {
	switch k {
	case kindRelease:
		return release.v
	case kindRollback:
		return rollback.v
	case kindRestore:
		return restore.v
	}
	panic("remote.byKind: no activation kind " + strconv.Itoa(int(k)))
}

// word is the kind's name in the activity's log and in the activating mark (ActivatingFile).
func (k activationKind) word() string {
	return byKind(k, forRelease(activity.KindRelease), forRollback(activity.KindRollback), forRestore(activity.KindRestore))
}

// kindOf is the kind of an activation asked as a rollback or not, with a restore's options or
// none.
func kindOf(rollback bool, restore *RestoreOptions) activationKind {
	switch {
	case restore != nil:
		return kindRestore
	case rollback:
		return kindRollback
	}
	return kindRelease
}
