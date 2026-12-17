package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	pathpkg "path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/compose-spec/compose-go/v2/template"
	"github.com/moby/patternmatcher"
	"github.com/moby/patternmatcher/ignorefile"
	"go.yaml.in/yaml/v3"

	"github.com/hanoii/devopsy-cli/internal/gitrepo"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// contextHashVersion goes into every hash, so a change to what is hashed
// changes every hash instead of silently matching old ones.
const contextHashVersion = "devopsy context-hash 2"

// ContextHash is `devopsy --context-hash [<service>]`: a hash of what a
// service's image is built from, at the git commit HEAD. Like Platform's tree
// id, it only changes when the image's inputs change, so a project can reuse
// an image across commits that only touch other files. It covers:
//
//   - the files of the build context that git tracks, filtered by the
//     dockerignore file Docker uses (moby's patternmatcher, Docker's own
//     rules): <Dockerfile>.dockerignore next to the Dockerfile, else
//     .dockerignore in the context;
//   - the Dockerfile, wherever it is, even ignored in the context;
//   - the service's whole build: section, interpolated (args, target...);
//   - each base image (an external FROM: not a stage, not scratch), by the
//     digest its reference has in the registry now (BaseDigest, no pull),
//     so a base that moved (alpine:3 patched) makes a new hash and the
//     caller builds; always, no opt out: a hash that ignored bases kept
//     patches from ever arriving. A base pinned by digest is its
//     reference. No answer fails the hash: errors go towards a build.
//
// Not covered: images in COPY --from and anything the build downloads.
// Uncommitted and untracked files are not either: build from a git
// export of HEAD, or the hash does not describe the image.
// Git runs through environ's PATH and with environ (gitrepo).
func ContextHash(p *loadedProject, service string, environ []string) (string, error) {
	build, service, err := serviceBuild(p.composeFile, service)
	if err != nil {
		return "", err
	}
	if err := interpolate(build, p.env); err != nil {
		return "", fmt.Errorf("service %s: build: %w", service, err)
	}
	if _, ok := build["additional_contexts"]; ok {
		return "", fmt.Errorf("service %s: build: additional_contexts is not supported: their files would not be in the hash", service)
	}
	normalizeArgs(build, p.env)

	contextPath := "."
	if v, ok := build["context"].(string); ok && v != "" {
		contextPath = v
	}
	if strings.Contains(contextPath, "://") || strings.HasPrefix(contextPath, "git@") {
		return "", fmt.Errorf("service %s: build: context %s is not a local directory", service, contextPath)
	}
	if !filepath.IsAbs(contextPath) {
		contextPath = filepath.Join(filepath.Dir(p.composeFile), contextPath)
	}

	dir := gitrepo.At(filepath.Dir(p.composeFile), environ)
	// Build names the flag before every error of this one.
	if !dir.In() {
		return "", fmt.Errorf("hashes the files git tracks, and %s is in no git repository", filepath.Dir(p.dir))
	}
	out, err := dir.Output("rev-parse", "--show-toplevel", "--show-prefix")
	if err != nil {
		return "", err
	}
	gitRoot, prefix, _ := strings.Cut(strings.TrimSuffix(string(out), "\n"), "\n")
	in := repoPlace{top: gitRoot, prefix: prefix, dir: dir.Dir()}
	contextRel, err := in.path(contextPath)
	if err != nil {
		return "", fmt.Errorf("service %s: build context: %w", service, err)
	}
	git := gitrepo.At(gitRoot, environ)

	h := sha256.New()
	fmt.Fprintln(h, contextHashVersion)
	buildJSON, err := json.Marshal(build)
	if err != nil {
		return "", err
	}
	fmt.Fprintf(h, "build %s\n", buildJSON)

	// The Dockerfile, unless it is inline (then it is in the build: JSON).
	var ignoreFiles []string
	var dockerfileText string
	if inline, ok := build["dockerfile_inline"]; ok {
		dockerfileText = fmt.Sprint(inline)
	} else {
		dockerfile := "Dockerfile"
		if v, ok := build["dockerfile"].(string); ok && v != "" {
			dockerfile = v
		}
		if !filepath.IsAbs(dockerfile) {
			dockerfile = filepath.Join(contextPath, dockerfile)
		}
		dockerfileRel, err := in.path(dockerfile)
		if err != nil {
			return "", fmt.Errorf("service %s: dockerfile: %w", service, err)
		}
		blob, text, committed, err := committedFile(git, dockerfileRel)
		if err != nil {
			return "", err
		}
		if !committed {
			return "", fmt.Errorf("service %s: dockerfile %s is not committed", service, dockerfileRel)
		}
		fmt.Fprintf(h, "dockerfile %s\n", blob)
		ignoreFiles = append(ignoreFiles, dockerfileRel+".dockerignore")
		dockerfileText = string(text)
	}
	args, _ := build["args"].(map[string]string)
	for _, ref := range baseImages(dockerfileText, args) {
		digest := ref
		if !strings.Contains(ref, "@") {
			if digest, err = BaseDigest(ref); err != nil {
				return "", fmt.Errorf("service %s: base image %s: %w", service, ref, err)
			}
		}
		fmt.Fprintf(h, "base %s %s\n", ref, digest)
	}
	ignoreFiles = append(ignoreFiles, joinRel(contextRel, ".dockerignore"))

	var patterns []string
	for _, f := range ignoreFiles {
		// A file HEAD does not hold is none; git failing is an error, never no file: a hash
		// without the dockerignore's patterns describes another context.
		_, content, committed, err := committedFile(git, f)
		if err != nil {
			return "", err
		}
		if !committed {
			continue
		}
		if patterns, err = ignorefile.ReadAll(bytes.NewReader(content)); err != nil {
			return "", fmt.Errorf("%s: %w", f, err)
		}
		fmt.Fprintf(h, "dockerignore %s\n", f)
		break
	}
	pm, err := patternmatcher.New(patterns)
	if err != nil {
		return "", fmt.Errorf("dockerignore: %w", err)
	}

	lsArgs := []string{"ls-tree", "-r", "-z", "--full-tree", "HEAD"}
	if contextRel != "." {
		lsArgs = append(lsArgs, "--", contextRel)
	}
	if out, err = git.Output(lsArgs...); err != nil {
		return "", err
	}
	for _, entry := range strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		if entry == "" {
			continue
		}
		// <mode> <type> <object>\t<path>
		meta, path, ok := strings.Cut(entry, "\t")
		if !ok {
			return "", fmt.Errorf("git ls-tree: unexpected line %q", entry)
		}
		if contextRel != "." {
			path = strings.TrimPrefix(path, contextRel+"/")
		}
		excluded, err := pm.MatchesOrParentMatches(path)
		if err != nil {
			return "", fmt.Errorf("dockerignore: %w", err)
		}
		if excluded {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) != 3 {
			return "", fmt.Errorf("git ls-tree: unexpected line %q", entry)
		}
		fmt.Fprintf(h, "%s %s\t%s\n", fields[0], fields[2], path)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// committedFile is the file at path, relative to git's top, in HEAD: its blob's id and content,
// and committed false when HEAD holds no file there (nothing, a directory, a submodule's commit),
// as Docker reads no patterns from a directory. Git failing is an error (gitrepo.HeadHolds).
func committedFile(git gitrepo.Repo, path string) (blob string, content []byte, committed bool, err error) {
	obj, held, err := git.HeadHolds(path)
	if err != nil || !held || obj.Type != "blob" {
		return "", nil, false, err
	}
	if content, err = git.Output("cat-file", "blob", obj.ID); err != nil {
		return "", nil, false, err
	}
	return obj.ID, content, true, nil
}

// BaseDigest is the digest ref has in its registry now, asked without
// pulling (an image index's digest for a multi-platform image): what
// --context-hash folds in for each base image. Tests replace it.
var BaseDigest = func(ref string) (string, error) {
	cmd := exec.Command("docker", "buildx", "imagetools", "inspect", "--format", "{{.Manifest.Digest}}", ref)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	digest := strings.TrimSpace(string(out))
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("no digest from its registry: %s", msg)
	}
	if !digestRe.MatchString(digest) {
		return "", fmt.Errorf("no digest from its registry: docker buildx imagetools inspect said %q", digest)
	}
	return digest, nil
}

var digestRe = regexp.MustCompile(`^[a-z0-9]+:[a-f0-9]{32,}$`)

// baseImages are the external images a Dockerfile's stages start from,
// in order, once each: FROM's image, its global ARGs (those before the
// first FROM) expanded with args (the build's), else their defaults,
// leaving out earlier stages' names and scratch. Lines are joined at the
// escape character (`# escape=` honored), comments and heredocs'
// contents skipped.
func baseImages(dockerfile string, args map[string]string) []string {
	escape := `\`
	vars := map[string]string{}
	lookup := func(k string) (string, bool) { v, ok := vars[k]; return v, ok }
	stages := map[string]bool{}
	var bases []string
	seenFrom, directives := false, true
	var heredocs []string
	var cur string
	for _, line := range strings.Split(strings.ReplaceAll(dockerfile, "\r\n", "\n"), "\n") {
		if len(heredocs) > 0 {
			if strings.TrimSpace(line) == heredocs[0] {
				heredocs = heredocs[1:]
			}
			continue
		}
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			if directives {
				if k, v, ok := strings.Cut(strings.TrimSpace(trimmed[1:]), "="); ok && strings.EqualFold(strings.TrimSpace(k), "escape") {
					escape = strings.TrimSpace(v)
					continue
				}
			}
			continue
		}
		if trimmed == "" {
			continue
		}
		directives = false
		if strings.HasSuffix(trimmed, escape) && escape != "" {
			cur += strings.TrimSuffix(trimmed, escape) + " "
			continue
		}
		instr := strings.TrimSpace(cur + trimmed)
		cur = ""
		for _, m := range heredocRe.FindAllStringSubmatch(instr, -1) {
			heredocs = append(heredocs, m[1])
		}
		fields := strings.Fields(instr)
		if len(fields) < 2 {
			continue
		}
		switch strings.ToUpper(fields[0]) {
		case "ARG":
			if seenFrom {
				continue
			}
			for _, a := range fields[1:] {
				k, v, hasDefault := strings.Cut(a, "=")
				if val, ok := args[k]; ok {
					vars[k] = val
				} else if hasDefault {
					v, _ = template.Substitute(strings.Trim(v, `"'`), lookup)
					vars[k] = v
				}
			}
		case "FROM":
			seenFrom = true
			rest := fields[1:]
			for len(rest) > 0 && strings.HasPrefix(rest[0], "--") {
				rest = rest[1:]
			}
			if len(rest) == 0 {
				continue
			}
			ref, err := template.Substitute(rest[0], lookup)
			if err != nil {
				ref = rest[0]
			}
			if !stages[strings.ToLower(ref)] && !strings.EqualFold(ref, "scratch") && !slices.Contains(bases, ref) {
				bases = append(bases, ref)
			}
			// A stage's name counts from the next FROM on.
			if len(rest) >= 3 && strings.EqualFold(rest[1], "AS") {
				stages[strings.ToLower(rest[2])] = true
			}
		}
	}
	return bases
}

// heredocRe finds a heredoc's end word in an instruction (<<EOF, <<-EOF,
// <<"EOF").
var heredocRe = regexp.MustCompile(`<<-?["']?([A-Za-z_][A-Za-z0-9_]*)["']?`)

// serviceBuild returns a service's build: section from the compose file, as
// a map (the short form, a string, is the context). With no service given,
// the only service with a build: section.
func serviceBuild(composeFile, service string) (map[string]any, string, error) {
	data, err := os.ReadFile(composeFile)
	if err != nil {
		return nil, "", err
	}
	var doc struct {
		Services map[string]map[string]any `yaml:"services"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, "", fmt.Errorf("%s: %w", composeFile, err)
	}
	if service == "" {
		var built []string
		for name, s := range doc.Services {
			if _, ok := s["build"]; ok {
				built = append(built, name)
			}
		}
		sort.Strings(built)
		if len(built) != 1 {
			return nil, "", &report.Failure{Msg: fmt.Sprintf("%s: %d services have a build: section (%s)", composeFile, len(built), strings.Join(built, ", ")), Remedies: []report.Remedy{report.Offer(report.Fix, "name one:", report.Cmd("devopsy --context-hash "+report.ServicePlaceholder.Word, report.ServicePlaceholder))}}
		}
		service = built[0]
	}
	s, ok := doc.Services[service]
	if !ok {
		return nil, "", fmt.Errorf("%s: no service %s", composeFile, service)
	}
	// An override could change the build, and merging it as compose does is
	// not worth it: refuse rather than hash something else.
	for _, name := range []string{"compose.override.yaml", "compose.override.yml"} {
		override := filepath.Join(filepath.Dir(composeFile), name)
		data, err := os.ReadFile(override)
		if err != nil {
			continue
		}
		var o struct {
			Services map[string]map[string]any `yaml:"services"`
		}
		if err := yaml.Unmarshal(data, &o); err != nil {
			return nil, "", fmt.Errorf("%s: %w", override, err)
		}
		if _, ok := o.Services[service]["build"]; ok {
			return nil, "", fmt.Errorf("%s: service %s: build: in an override is not supported", override, service)
		}
	}
	switch b := s["build"].(type) {
	case string:
		return map[string]any{"context": b}, service, nil
	case map[string]any:
		return b, service, nil
	case nil:
		return nil, "", fmt.Errorf("%s: service %s has no build: section", composeFile, service)
	default:
		return nil, "", fmt.Errorf("%s: service %s: unexpected build: section", composeFile, service)
	}
}

// interpolate replaces ${VAR} in every string of v, in place, as compose
// does, with the project's variables.
func interpolate(v any, env *Env) error {
	var walk func(v any) (any, error)
	walk = func(v any) (any, error) {
		switch t := v.(type) {
		case string:
			return template.Substitute(t, env.Lookup)
		case map[string]any:
			for k, e := range t {
				r, err := walk(e)
				if err != nil {
					return nil, err
				}
				t[k] = r
			}
		case []any:
			for i, e := range t {
				r, err := walk(e)
				if err != nil {
					return nil, err
				}
				t[i] = r
			}
		}
		return v, nil
	}
	_, err := walk(v)
	return err
}

// normalizeArgs turns build args, a map or a list of KEY=value, into a map,
// with the values compose would pass: a key without a value takes it from
// the environment, and is left out when it is not set there.
func normalizeArgs(build map[string]any, env *Env) {
	args := map[string]string{}
	set := func(k string, v any, hasValue bool) {
		if !hasValue || v == nil {
			if val, ok := env.Lookup(k); ok {
				args[k] = val
			}
			return
		}
		args[k] = fmt.Sprint(v)
	}
	switch a := build["args"].(type) {
	case map[string]any:
		for k, v := range a {
			set(k, v, true)
		}
	case []any:
		for _, e := range a {
			k, v, ok := strings.Cut(fmt.Sprint(e), "=")
			set(k, v, ok)
		}
	default:
		return
	}
	build["args"] = args
}

// repoPlace is a directory's place in its git repository, as git gives it: the repository's top
// and the directory's prefix there.
type repoPlace struct{ top, prefix, dir string }

// path is path relative to the repository's top, slash-separated, refusing paths outside it.
// Only git places the directory: a path typed in another case or Unicode form on macOS is one
// directory git spells its own way. path is placed from the directory, both with their links
// resolved, as they were typed.
func (p repoPlace) path(path string) (string, error) {
	rel, err := filepath.Rel(realPath(p.dir), realPath(path))
	if err != nil {
		return "", fmt.Errorf("%s is outside the git repository %s", path, p.top)
	}
	rel = pathpkg.Join(p.prefix, filepath.ToSlash(rel))
	if rel == ".." || strings.HasPrefix(rel, "../") {
		return "", fmt.Errorf("%s is outside the git repository %s", path, p.top)
	}
	return rel, nil
}

// realPath resolves symlinks in path, also when it does not exist: through its
// closest existing parent.
func realPath(path string) string {
	path = filepath.Clean(path)
	if r, err := filepath.EvalSymlinks(path); err == nil {
		return r
	}
	parent := filepath.Dir(path)
	if parent == path {
		return path
	}
	return filepath.Join(realPath(parent), filepath.Base(path))
}

func joinRel(dir, name string) string {
	if dir == "." {
		return name
	}
	return dir + "/" + name
}
