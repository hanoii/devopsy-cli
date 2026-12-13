package remote

import (
	"strconv"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// activationKind is what an activation makes current. This file alone names the kinds: every
// other site that differs by kind answers for all of them through byKind.
type activationKind int

// The kinds start past the zero value: an activation whose kind was never set answers for none
// (byKind panics), never as a release.
const (
	// kindRelease: new code, uploaded, made current.
	kindRelease activationKind = iota + 1
	// kindRollback: the newest live release older than current, current again.
	kindRollback
	// kindRestore: a new release made from a snapshot's copy, its data with it.
	kindRestore
)

// activationKinds are the kinds, for a reader of a kind's word that an activation left on a
// server (ActivatingFile): kindWords, byKindWord.
var activationKinds = []activationKind{kindRelease, kindRollback, kindRestore}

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

// kindWords is the words of the kinds that answer true, in the kinds' order, for a script that
// tells the kind its mark holds (read_activating's ra_kind) apart: a kind added answers there
// too, or the site does not compile.
func kindWords(release releaseAnswer[bool], rollback rollbackAnswer[bool], restore restoreAnswer[bool]) []string {
	var words []string
	for _, k := range activationKinds {
		if byKind(k, release, rollback, restore) {
			words = append(words, k.word())
		}
	}
	return words
}

// byKindWord is byKind for the kind word names (activationKind.word), false with no answer for
// any other word: a mark read from a server holds whatever was written there, and its reader
// says what such a word gets.
func byKindWord[T any](word string, release releaseAnswer[T], rollback rollbackAnswer[T], restore restoreAnswer[T]) (answer T, ok bool) {
	for _, k := range activationKinds {
		if k.word() == word {
			return byKind(k, release, rollback, restore), true
		}
	}
	return answer, false
}

// ActivateScript is a release's activation (activateScript): release id, uploaded, made
// current, its remote steps p the checkout's.
//
// With sync, a release syncs its parent's data once current, before
// the run step (SyncOptions): it stops the release's services labeled to,
// prints SyncMarker and waits for devopsy's go or abort on stdin.
func ActivateScript(t *Target, id string, projectName string, p Phases, sync *SyncOptions) string {
	if len(p.Run) == 0 {
		// runRemote refuses a release without one (remote.Steps).
		panic("remote.ActivateScript: a release without a run step")
	}
	return activateScript(&activation{t: t, project: projectName, kind: kindRelease, id: id, p: p, sync: sync})
}

// RollbackScript is a rollback's activation (activateScript): the newest live release older
// than current made current again, picked on the server, its steps its own, read from its
// config there. It takes no id, no steps and no sync: a rollback given a release's would be a
// state no command makes.
func RollbackScript(t *Target, projectName string) string {
	return activateScript(&activation{t: t, project: projectName, kind: kindRollback})
}

// RestoreScript is a full restore's activation (activateScript), of t's snapshot r.Snapshot: a
// new release, its id the server's, made from the snapshot's copy of its release, with no
// upload and its steps its own, its images from its snapshot's bookmarks, and the snapshot's
// data written between the images and the switch: the snapshot's tars checked whole before
// anything stops, then the set stopped, each entry and volume emptied and extracted, its
// history with it. Never marks the release it leaves rolled back: a rollback after it goes
// back there.
func RestoreScript(t *Target, projectName string, r *RestoreOptions) string {
	return activateScript(&activation{t: t, project: projectName, kind: kindRestore, restore: *r})
}
