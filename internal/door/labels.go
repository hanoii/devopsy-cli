package door

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// A label entry, of door: labels:, a vet's label: or the image metadata below, is a key or a
// namespace: a trailing * makes it a namespace, matching every key that starts with what is
// before it, whatever follows (a dot, an underscore, a slash), and anything else matches that
// key alone. Both fold case, with strings.ToLower on both sides as UnderPrefix does, never
// strings.EqualFold, which folds a few runes otherwise, so a match and an overlap never
// disagree: the tools reading labels fold, and one convention is on images in two cases (name,
// Name).

// LabelNamespace is an entry's stem and whether it is a namespace (its trailing *), the one
// reading of an entry's form.
func LabelNamespace(entry string) (string, bool) {
	return strings.CutSuffix(entry, "*")
}

// MatchesLabel says whether the label key matches entry (a key or a namespace).
func MatchesLabel(key, entry string) bool {
	if stem, ns := LabelNamespace(entry); ns {
		return UnderPrefix(key, stem)
	}
	return strings.ToLower(key) == strings.ToLower(entry)
}

// matchesAny says whether the label key matches one of entries.
func matchesAny(key string, entries []string) bool {
	return slices.ContainsFunc(entries, func(entry string) bool { return MatchesLabel(key, entry) })
}

// LabelsOverlap says whether some key matches both entries: two namespaces when one starts with
// the other, a key and a namespace when the key is in it, two keys when they are one.
func LabelsOverlap(a, b string) bool {
	as, aNS := LabelNamespace(a)
	bs, bNS := LabelNamespace(b)
	switch {
	case aNS && bNS:
		return UnderPrefix(as, bs) || UnderPrefix(bs, as)
	case aNS:
		return UnderPrefix(b, as)
	case bNS:
		return UnderPrefix(a, bs)
	}
	return strings.ToLower(a) == strings.ToLower(b)
}

// CheckLabelEntry refuses an entry that matches every label or none, or reads two ways: an empty
// one, a * alone, a * anywhere but last, or one ending in a dot, a namespace written without its
// *, which a reader takes for the namespace and the door would take for one key.
func CheckLabelEntry(entry string) error {
	stem, _ := LabelNamespace(entry)
	switch {
	case entry == "":
		return errors.New("an empty label, which would match none")
	case entry == "*":
		return errors.New("* alone, which would match every label")
	case strings.Contains(stem, "*"):
		return errors.New(entry + ": a * is only for a namespace, at its end (for example traefik.*)")
	case strings.HasSuffix(entry, "."):
		return errors.New(entry + ": a namespace ends in *; for every label under it, write " + entry + "*")
	}
	return nil
}

// ownLabels are the namespaces the door's own rules judge, devopsy's and compose's (checkLabels,
// LabelPasses, in their case there), which no entry of the admin's may overlap.
var ownLabels = []string{"devopsy.*", "com.docker.compose.*"}

// AdminCanLetThrough says whether a label key that does not pass (Policy.LabelPasses) is one the
// server's admin could let through (door: labels:), which the door's refusal says with the
// admin's code (UncheckedLabel): not in a namespace the door's own rules judge (ownLabels), in
// any case, nor a vet's, which CheckLabels refuses as an admin's entry.
func (p Policy) AdminCanLetThrough(key string) bool {
	return !matchesAny(key, ownLabels) && !p.Vetted(key)
}

// CheckLabels refuses a server's entries, its vets' (door: vets:) and those it lets through
// (door: labels:), that read two ways: one CheckLabelEntry refuses, and one that overlaps the
// door's own (ownLabels) or, for a vet's, another vet's, a door: labels: one or image metadata
// (LabelsOverlap): a label matching both would be judged by two vets, by a vet and let through,
// or let through past the door's own rules. Entries of door: labels: may overlap each other and
// image metadata, all letting labels through alike.
func CheckLabels(vets, labels []string) error {
	for _, v := range vets {
		if err := CheckLabelEntry(v); err != nil {
			return fmt.Errorf("vets: %w", err)
		}
	}
	for _, l := range labels {
		if err := CheckLabelEntry(l); err != nil {
			return fmt.Errorf("labels: %w", err)
		}
	}
	overlapping := func(entry string, others []string) (string, bool) {
		i := slices.IndexFunc(others, func(o string) bool { return LabelsOverlap(entry, o) })
		if i < 0 {
			return "", false
		}
		return others[i], true
	}
	for i, v := range vets {
		// An image's metadata passes on an image, where a vet's label is refused.
		if m, ok := overlapping(v, metadataLabels); ok {
			return fmt.Errorf("vets: %s overlaps %s, image metadata the door lets through", v, m)
		}
		if w, ok := overlapping(v, vets[i+1:]); ok {
			return fmt.Errorf("vets: %s overlaps the vet of %s", v, w)
		}
		if o, ok := overlapping(v, ownLabels); ok {
			return fmt.Errorf("vets: %s overlaps %s, whose labels the door's own rules judge", v, o)
		}
	}
	for _, l := range labels {
		if v, ok := overlapping(l, vets); ok {
			return fmt.Errorf("labels: %s overlaps the vet of %s", l, v)
		}
		if o, ok := overlapping(l, ownLabels); ok {
			return fmt.Errorf("labels: %s overlaps %s, whose labels the door's own rules judge", l, o)
		}
	}
	return nil
}

// metadataLabels are the labels that pass on a service and an image whatever the server's admin
// lists (LabelPasses): those whose convention, or whose namespace's owner, says who reads them,
// and that nothing acts on unattended on a container, read if at all from an image someone
// names at a build (s2i, pack). A base gives them to every image built on it and Docker cannot
// unset an inherited label, so a project building on such a base could never remove them. A
// label here can never be refused or vetted by an admin (no vet may overlap one), so one a tool
// on a host acts on stays out, and so does a namespace whose owner names no reader: io.k8s.*
// whole, the Atomic convention's commands (run, install, help, which its CLI runs on the host),
// io.containers.* (Podman acts on it), com.docker.*.
var metadataLabels = []string{
	// The OCI image spec's annotations and Label Schema's.
	"org.opencontainers.*", "org.label-schema.*",
	// Builders' records of their builds: buildah's and podman's, Cloud Native Buildpacks'.
	"io.buildah.*", "io.buildpacks.*",
	// OpenShift's image metadata and s2i's (io.s2i.* its older names), Red Hat's bookkeeping, and
	// the two descriptions of Kubernetes' namespace on those images.
	"io.openshift.*", "io.s2i.*", "com.redhat.*", "io.k8s.description", "io.k8s.display-name",
	// Dockerfile's deprecated MAINTAINER, and the Atomic convention's descriptive labels, its
	// commands left out; cpe is on every UBI image, in no convention.
	"maintainer", "name", "version", "release", "architecture", "build-date", "vendor", "url",
	"summary", "description", "usage", "vcs-type", "vcs-url", "vcs-ref", "authoritative-source-url",
	"distribution-scope", "changelog-url", "cpe",
}

// metadata says whether a label key is image metadata.
func metadata(key string) bool { return matchesAny(key, metadataLabels) }
