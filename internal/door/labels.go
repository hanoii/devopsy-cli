package door

import (
	"errors"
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

// MatchesLabel says whether the label key matches entry (a key or a namespace).
func MatchesLabel(key, entry string) bool {
	if ns, ok := strings.CutSuffix(entry, "*"); ok {
		return UnderPrefix(key, ns)
	}
	return strings.ToLower(key) == strings.ToLower(entry)
}

// LabelsOverlap says whether some key matches both entries: two namespaces when one starts with
// the other, a key and a namespace when the key is in it, two keys when they are one.
func LabelsOverlap(a, b string) bool {
	an, aNS := strings.CutSuffix(a, "*")
	bn, bNS := strings.CutSuffix(b, "*")
	switch {
	case aNS && bNS:
		return UnderPrefix(an, bn) || UnderPrefix(bn, an)
	case aNS:
		return UnderPrefix(b, an)
	case bNS:
		return UnderPrefix(a, bn)
	}
	return strings.ToLower(a) == strings.ToLower(b)
}

// CheckLabelEntry refuses an entry that matches every label or none, or reads two ways: an empty
// one, a * alone, a * anywhere but last, or one ending in a dot, which no key does, and which
// was meant as its namespace (its fix the same with a * after it).
func CheckLabelEntry(entry string) error {
	switch {
	case entry == "":
		return errors.New("an empty label, which would match none")
	case entry == "*":
		return errors.New("* alone, which would match every label")
	case strings.Contains(strings.TrimSuffix(entry, "*"), "*"):
		return errors.New(entry + ": a * is only for a namespace, at its end (for example traefik.*)")
	case strings.HasSuffix(entry, "."):
		return errors.New(entry + ": no label ends in a dot; for every label under it, write " + entry + "*")
	}
	return nil
}

// metadataLabels are the labels that pass on a service and an image whatever the server's admin
// lists (LabelPasses): those whose convention, or whose namespace's owner, says who reads them,
// and that nothing acts on unattended on a container, read if at all from an image someone
// names at a build (s2i, pack). A base gives them to every image built on it and Docker cannot
// unset an inherited label, so a project building on such a base could never remove them. A
// label here can never be refused or vetted by an admin (no vet may overlap one), so one a tool
// on a host acts on stays out: io.k8s.* whole (Kubernetes tools on a host manage containers by
// label), the Atomic convention's commands (run, install, help, which its CLI runs on the
// host), io.containers.* (Podman acts on it), com.docker.*.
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

// Metadata is the labels image metadata is (metadataLabels), for a config's check that no vet's
// label overlaps one.
func Metadata() []string { return slices.Clone(metadataLabels) }

// metadata says whether a label key is image metadata.
func metadata(key string) bool {
	return slices.ContainsFunc(metadataLabels, func(entry string) bool { return MatchesLabel(key, entry) })
}
