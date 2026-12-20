package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/klauspost/compress/zstd"
)

// claim makes ref this project's, with its registry logins (config, the caller's docker
// config), its record of claimed images (door.Policy.Images, Names, ImagesFile) saying so
// after, by the image's id and the plain name asked (record), which the door then reads that
// name by (door.Policy.ImageRef): an
// image another project pulled with its own logins is this one's only once its own claim of
// it goes through, a public one at the cost of one fetch. Docker's daemon contacts no
// registry for it, which a registry the project names could send anywhere, another project's
// containers included: the door's client reads the manifest for the daemon's platform
// (platformManifest), the door's client copies the registry's own bytes (copyImage), the door
// checks every blob and each layer's content against the config (checkLayout), and loads them
// (loadImage), which
// leaves Docker's containerd store as a pull by digest does. An image of that digest already
// the project's, in the repository asked, is taken as it is (the skip). It gives the digest
// and that image, read by that digest: the name is anyone's on the server to move right after,
// so nothing reads it again, the record saying for the project what it is.
func (s *doorSide) claim(ref, config string) (string, images.Image, error) {
	// Every claim's name is one the door may claim, whoever asked: a request and the pull verb
	// refuse before anything runs, and this holds for every caller.
	if err := s.policy.Claimable(ref); err != nil {
		return "", images.Image{}, err
	}
	d, err := s.logins(config)
	if err != nil {
		return "", images.Image{}, err
	}
	// The floor first, under the logins as the manifest's read and the copy run (both buildx):
	// a read that failed for want of it would read as the registry's refusal of the logins.
	if err := s.hostReady(d); err != nil {
		return "", images.Image{}, fmt.Errorf("refused: %s: %w", ref, err)
	}
	// A project user logs in on the server alone (docker login, through the door), so the
	// way out is said in words: a command offered would run on the operator's machine.
	refused := &report.Failure{
		Msg:      "refused: " + ref + ": its registry gives this project's logins no such image",
		Details:  []string{"no login to it, a password changed since the login, or no image by that name and tag"},
		Remedies: []report.Remedy{report.Fix("log in to the registry as " + s.policy.User + " on the server (docker login, the password on stdin), or correct the image's name, then try again")},
	}
	g := s.claimCut()
	defer g.end()
	m, err := s.platformManifest(g, ref, d)
	if err != nil {
		if err == errNoRead {
			return "", images.Image{}, registryFailed(refused)
		}
		return "", images.Image{}, fmt.Errorf("refused: %s: %w", ref, err)
	}
	pinned := images.ByDigest(ref, m)
	// The skip: that digest in the repository asked, an image the project claimed. A bare id
	// is no key: a name by digest in another repository is no tag's to make. Read under the
	// server's images, and held before they are let go (claimLock).
	unlock, err := s.claimLock()
	if err != nil {
		return "", images.Image{}, fmt.Errorf("refused: %s: %w", ref, err)
	}
	if img, err := s.inspectImage(pinned); err == nil && slices.Contains(s.policy.Images, img.ID) {
		defer unlock()
		if err := s.hold(pinned, m); err != nil {
			return "", images.Image{}, fmt.Errorf("refused: %s: %w", ref, err)
		}
		if err := s.recordHeld(pinned, m, ref, false); err != nil {
			return "", images.Image{}, err
		}
		return m, img, nil
	}
	unlock()
	// Its line past the skip, the images' lock let go, before the fetch.
	l := s.writer.line(activity.KindImageFetch)
	l.Image, l.Digest = ref, m
	if err := s.factFirst(l); err != nil {
		return "", images.Image{}, err
	}
	if s.onFetch != nil {
		s.onFetch()
	}
	unlock, loaded, err := s.fetch(g, pinned, m, d)
	if unlock != nil {
		defer unlock()
	}
	if err != nil {
		// A load that failed may have left the name: no later claim skips onto it. Nothing
		// before the load touched the store, so a failed copy leaves the record as it was.
		if loaded {
			_ = s.unrecord(m)
		}
		return "", images.Image{}, fmt.Errorf("refused: %s: %w", ref, err)
	}
	img, err := s.inspectImage(pinned)
	if err != nil {
		return "", images.Image{}, fmt.Errorf("refused: %s: %w", ref, err)
	}
	// On the containerd store an image's id is its manifest's digest: any other is not what
	// the door loaded.
	if img.ID != m {
		return "", images.Image{}, report.Refused(fmt.Errorf("refused: %s: %s goes by %s, not the %s loaded", ref, pinned, img.ID, m))
	}
	if err := s.hold(pinned, m); err != nil {
		return "", images.Image{}, fmt.Errorf("refused: %s: %w", ref, err)
	}
	if err := s.recordHeld(pinned, m, ref, true); err != nil {
		return "", images.Image{}, err
	}
	return m, img, nil
}

// stderr is where the door writes what it ran said (a load's, a copy's output): its logger's
// writer, the door's output (heldOut), held while the door holds a lock another's request takes.
func (s *doorSide) stderr() io.Writer { return cmp.Or(s.log, report.Default()).Writer() }

// claimLock holds the server's image lock (the deploy user's, in root) shared for a claim's
// stretch on the store, from its skip's read or its load to its hold: a removal of anyone's,
// which takes the lock exclusively, then never runs between the image landing and the hold
// that keeps it (hold). Its wait is bounded and said as every lock wait is (imagesLock),
// and its holder written as the project claiming, which a removal's wait names. Only the
// door holds it, for that stretch alone: a project user never opens the lock, whose
// exclusive holder would hold every removal on the server.
func (s *doorSide) claimLock() (func(), error) {
	if s.imagesRoot == "" {
		return nil, errors.New("the server has no release root, where its image lock is")
	}
	return imagesLock{root: s.imagesRoot, how: syscall.LOCK_SH, bound: s.bound.within(waitBound), who: s.policy.Project, doing: "claiming"}.take(context.Background(), cmp.Or(s.log, report.Default()))
}

// hold tags the image a claim got (pinned, by its digest m) with the project's claim hold
// (images.ClaimHold), in its repository: a hold every removal counts (images' holding), so it
// stays until the project's own bookmark replaces the hold (unclaim) or its next pruning
// takes it (dropClaimHolds), whoever else ran it and went.
func (s *doorSide) hold(pinned, m string) error {
	h := images.ClaimHold(images.RepoOf(pinned), s.policy.Project, m)
	if out, err := s.docker("tag", pinned, h).CombinedOutput(); err != nil {
		// Docker's own words, else its exit.
		if said := strings.TrimSpace(string(out)); said != "" {
			return fmt.Errorf("could not hold it (%s): %s", h, said)
		}
		return fmt.Errorf("could not hold it (%s): %w", h, err)
	}
	return nil
}

// registryFailure is a claim's failure that is its registry's (a tag or a platform it does not
// have, logins it refuses, an image it does not serve to the copy, a read it left unanswered
// past its time, a registry no request reached or that failed), never the door's refusal of what
// it served: a release's event, which the pull verb says and does not log (doorSide.pull). Made
// by registryFailed, for a silent registry by registryRead, a wait that ran out, and for one
// buildx says no refusal of by registryError, no refusal.
type registryFailure struct{ error }

func (r registryFailure) Unwrap() error { return r.error }

// registryFailed is err as a registryFailure, a refusal of the check's (report.Refused): what
// the project asks (an image's name, its tag, the logins it gave) is not what its registry
// serves it, for the project to fix, as its words say. A registry that failed the read
// otherwise reads the same, its error the same errNoRead; one the door ended, silent past its
// read's time, is a registryFailure of a wait that ran out, and one buildx says no refusal of
// of errUntold, neither a refusal (registryRead, registryError).
func registryFailed(err error) registryFailure { return registryFailure{report.Refused(err)} }

// hostReady is the floor a claim needs (dockerFloor: the containerd image store and buildx)
// for this door process, read once, its buildx the one that reads the manifest and copies: read
// under the logins' DOCKER_CONFIG, as those run, since Docker finds a plugin in
// $DOCKER_CONFIG/cli-plugins first, so the deploy user's ~/.docker could hold another buildx.
func (s *doorSide) hostReady(logins string) error {
	_, err := s.hostChecked.get(func() (struct{}, error) {
		env := append(slices.Clone(s.env), "DOCKER_CONFIG="+logins)
		return struct{}{}, floorError(dockerFloor(s.real, env, floorStore, floorBuildx))
	})
	return err
}

// fetch copies the image pinned names (<repo>@m) from its registry as it is, with the logins
// in the DOCKER_CONFIG dir logins, and loads it, in a work directory of the claim's (g), the
// load under the server's images (claimLock), which it gives back to let go once the claim
// holds the image; the copy and its checks touch no store, and hold nothing. It says whether
// the load ran.
func (s *doorSide) fetch(g *claimCut, pinned, m, logins string) (unlock func(), loaded bool, err error) {
	work, err := g.workDir()
	if err != nil {
		return nil, false, err
	}
	layout := filepath.Join(work, "layout")
	if err := s.copyImage(g.run, pinned, layout, logins); err != nil {
		return nil, false, err
	}
	blobs, manifest, err := checkLayout(layout, m)
	if err != nil {
		return nil, false, err
	}
	if unlock, err = s.claimLock(); err != nil {
		return nil, false, err
	}
	return unlock, true, s.loadImage(g.run, pinned, m, manifest, layout, blobs)
}

// claimCut is what a claim has running and on disk while it reads, copies and loads: its work
// directories, which go when it ends (claimCut.end), on a failure too, and the one child it
// runs at a time. A SIGINT, SIGTERM or SIGHUP meanwhile stops that child's process group (the
// docker CLI and the plugin it runs, buildx, which a signal to the door alone never reaches),
// starts no other, removes the request's work directories, the claim's among them, and ends
// the door with the signal's exit: a
// release cancelled mid-fetch would otherwise leave the whole image in <space>/work for a day.
type claimCut struct {
	s     *doorSide
	mu    sync.Mutex
	child *exec.Cmd
	work  []string
	cut   bool
	ch    chan os.Signal
	done  chan struct{}
}

// claimCut starts a claim's watch for the signals.
func (s *doorSide) claimCut() *claimCut {
	g := &claimCut{s: s, ch: make(chan os.Signal, 1), done: make(chan struct{})}
	signal.Notify(g.ch, interruptSignals()...)
	go func() {
		select {
		case sig := <-g.ch:
			g.cutBy(sig)
		case <-g.done:
		}
	}()
	return g
}

// cutBy ends the door on sig: the child's group stopped (stopGroup, its traps run), the
// request's work directories, the claim's among them, removed, and the signal's own exit.
func (g *claimCut) cutBy(sig os.Signal) {
	g.mu.Lock()
	g.cut = true
	if g.child != nil && g.child.Process != nil {
		// Its waiter, runUnder's or runSaid's, reaps it meanwhile.
		stopGroup(g.child.Process.Pid)
	}
	g.s.madeMu.Lock()
	for _, d := range g.s.made {
		g.s.removeWork(d)
	}
	flushDoorOut()
	os.Exit(128 + int(sig.(syscall.Signal)))
}

// workDir is a work directory of the door's (workDir) that goes with the claim, made under the
// claim's lock, so a signal finds it recorded once it is there.
func (g *claimCut) workDir() (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	d, err := g.s.workDir("")
	if err == nil {
		g.work = append(g.work, d)
	}
	return d, err
}

// run runs c, what it does in a wait's words, in a process group of its own, which a signal
// stops whole, or not at all once a signal came, bounded only by the request's shared bound
// (runUnder).
func (g *claimCut) run(c *exec.Cmd, what string) error { return g.runUnder(c, g.s.bound.cut(what, 0)) }

// runUnder is run, its process group killed once r's bound passed (none when 0): its own, or what
// is left of the request's shared bound when that is less (a judge's claim, doorSide.bound),
// which makes its end a wait that ran out, as its own does for a run that stalls (runCut.ended).
func (g *claimCut) runUnder(c *exec.Cmd, r runCut) error {
	if err := g.start(c); err != nil {
		return err
	}
	defer g.ended()
	return r.wait(c)
}

// runSaid is run, waited for through w, said and bounded as every wait is, ending the moment
// c exits (boundedWait.done), its process group ended once w's bound ends the wait
// (stopGroup): killed says it was, err is the run's.
func (g *claimCut) runSaid(c *exec.Cmd, w boundedWait, log *report.Logger) (killed bool, err error) {
	if err := g.start(c); err != nil {
		return false, err
	}
	defer g.ended()
	done := make(chan struct{})
	go func() { err = c.Wait(); close(done) }()
	w.done = done
	if w.wait(context.Background(), log, func() (bool, error) {
		select {
		case <-done:
			return true, nil
		default:
			return false, nil
		}
	}) != nil {
		stopGroup(c.Process.Pid)
		<-done
		return true, err
	}
	return false, err
}

// start starts c in a process group of its own, as the claim's one child, which a signal stops
// whole, or not at all once a signal came.
func (g *claimCut) start(c *exec.Cmd) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.cut {
		return errors.New("cut by a signal")
	}
	ownGroup(c)
	if err := c.Start(); err != nil {
		return err
	}
	g.child = c
	return nil
}

// ended is the end of the claim's child: a signal then has none to stop.
func (g *claimCut) ended() {
	g.mu.Lock()
	g.child = nil
	g.mu.Unlock()
}

// end stops the watch and removes the claim's work directories.
func (g *claimCut) end() {
	signal.Stop(g.ch)
	// A signal that came as the claim ended, still unread (the watch might take done first):
	// it ends the door as it would have a moment before, never lost.
	select {
	case sig := <-g.ch:
		g.cutBy(sig)
	default:
	}
	close(g.done)
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, d := range g.work {
		g.s.removeWork(d)
	}
	g.work = nil
}

// copyImage writes the registry's own bytes of pinned into an OCI layout at dir, with the door's
// client, as the manifest's read: buildx imagetools, with its builder's settings (a mirror, a
// CA) and the project's logins, under the door's group, which the firewall holds.
// --prefer-index=false keeps pinned's manifest as it is, never wrapped in an index of another
// digest. What it says goes to stderr on a failure.
func (s *doorSide) copyImage(run func(*exec.Cmd, string) error, pinned, dir, logins string) error {
	b, err := s.builder()
	if err != nil {
		return unrefused(err)
	}
	var said bytes.Buffer
	c := s.docker("buildx", "imagetools", "create", "--prefer-index=false", "--tag", "oci-layout://"+dir+":claim", pinned)
	c.Env = append(append(slices.Clone(s.env), b...), "DOCKER_CONFIG="+logins)
	c.Stdout, c.Stderr = &said, &said
	if err := run(c, "copying the image from its registry"); err != nil {
		s.stderr().Write(said.Bytes())
		return waitOr(err, registryError(said.Bytes(), registryFailed(copyRefused())))
	}
	return nil
}

// copyRefused is a claim's copy its registry refused, the manifest read: a blob's refusal often
// comes from the store the registry sends its content from, so a login is named as one cause
// only, never promised as the fix.
func copyRefused() error {
	return &report.Failure{
		Msg:     "its registry refused the image's content to this project",
		Details: []string{"this project's logins to it may be the cause, or the store the registry serves its content from"},
	}
}

// ociDigest is a blob's name in a layout, a sha256.
var ociDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// layoutManifest is the part of an image manifest a load reads: its own media type, its config
// and its layers, each a blob by digest and size, a layer's of its kind. An index has no config.
type layoutManifest struct {
	MediaType string `json:"mediaType"`
	Config    *struct {
		Digest string `json:"digest"`
		Size   int64  `json:"size"`
	} `json:"config"`
	Layers []struct {
		MediaType string `json:"mediaType"`
		Digest    string `json:"digest"`
		Size      int64  `json:"size"`
	} `json:"layers"`
	Manifests []json.RawMessage `json:"manifests"`
}

// layerKinds are the layers a claim takes, by media type, and whether each is compressed: any
// other (a foreign or nondistributable layer, an encrypted one, one containerd does not take
// for a layer and would leave out of its pairing with the config's diff_ids) refuses it.
var layerKinds = map[string]bool{
	"application/vnd.oci.image.layer.v1.tar":            false,
	"application/vnd.oci.image.layer.v1.tar+gzip":       true,
	"application/vnd.oci.image.layer.v1.tar+zstd":       true,
	"application/vnd.docker.image.rootfs.diff.tar.gzip": true,
}

// layerRead is how checkLayout reads a blob: no layer, a layer as it is, or a compressed one.
type layerRead int

const (
	notALayer layerRead = iota
	plainLayer
	compressedLayer
)

// layerContent is the sha256 of a layer's content, read from r as containerd unpacks it: a
// layer of a compressed kind decompressed by what its first bytes say (gzip, zstd, a zstd
// skippable frame, or none), one of a plain kind as it is. Read otherwise than containerd
// does, a layer would at worst be refused, never another's: its content is a function of the
// bytes its registry served.
func layerContent(r io.Reader, compressed bool) (string, error) {
	content := r
	if compressed {
		b := bufio.NewReader(r)
		head, _ := b.Peek(4)
		content = b
		switch {
		case len(head) >= 3 && head[0] == 0x1f && head[1] == 0x8b && head[2] == 0x08:
			z, err := gzip.NewReader(b)
			if err != nil {
				return "", err
			}
			defer z.Close()
			content = z
		case len(head) == 4 && (bytes.Equal(head, []byte{0x28, 0xb5, 0x2f, 0xfd}) || head[0]&0xf0 == 0x50 && bytes.Equal(head[1:], []byte{0x2a, 0x4d, 0x18})):
			z, err := zstd.NewReader(b, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(zstdWindow))
			if err != nil {
				return "", err
			}
			defer z.Close()
			content = z
		}
	}
	h := sha256.New()
	if _, err := io.Copy(h, content); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// anySize is the size checkLayout takes for a blob whose size no descriptor of the layout says.
const anySize = -1 << 62

// maxConfig is what the door reads at most of an image's config, which it holds whole.
const maxConfig = 16 << 20

// zstdWindow bounds the memory a zstd layer's decoder takes: zstd's highest levels, --ultra and
// --long, use windows up to 128 MiB.
const zstdWindow = 128 << 20

// checkLayout checks the layout imagetools wrote at dir for the manifest m, and gives the blobs
// a load takes (m's own, its config's, each layer's once) and m's media type: imagetools'
// index names m, m's bytes are m, it is an image manifest, each blob it names is a regular
// file whose sha256 is its name and whose size is the manifest's, each layer of a kind the
// door takes (layerKinds), and each layer's content, decompressed, the one its config names
// (rootfs.diff_ids, by position). Docker skips a blob its store holds without a word, so a
// layout missing one would load an image of another's blobs; and a load lands on the layers
// the server holds for the config's diff_ids without unpacking them, so a config naming
// another's over layers of junk would run another's files. With every layer's content its
// diff_id, an image lands only on content its registry served whole.
func checkLayout(dir, m string) ([]string, string, error) {
	// Its verdicts on what the registry served are the check's refusals; a file of the copy
	// that does not read is none.
	refused := func(format string, a ...any) error { return report.Refused(fmt.Errorf(format, a...)) }
	var index struct {
		Manifests []struct {
			Digest string `json:"digest"`
		} `json:"manifests"`
	}
	data, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if err != nil || json.Unmarshal(data, &index) != nil || !slices.ContainsFunc(index.Manifests, func(d struct {
		Digest string `json:"digest"`
	}) bool {
		return d.Digest == m
	}) {
		return nil, "", refused("the copy of its registry's image names no manifest %s", m)
	}
	// blob checks one blob, hashed as it streams (a layer may be larger than the door's
	// memory): its size the manifest's (any up to max for the manifest's own, whose size is
	// the index's to say, anySize), its bytes given when max is above 0 (the manifest's, the
	// config's), and for a layer (unpack) the sha256 of its content as containerd unpacks it
	// (layerContent), in the same read. A size below 0 is no descriptor's.
	blob := func(digest string, size, max int64, unpack layerRead) ([]byte, string, error) {
		if !ociDigest.MatchString(digest) {
			return nil, "", refused("a blob of no sha256: %q", digest)
		}
		if size < 0 && size != anySize {
			return nil, "", refused("the blob %s has a size below 0", digest)
		}
		path := filepath.Join(dir, "blobs", "sha256", strings.TrimPrefix(digest, "sha256:"))
		fi, err := os.Lstat(path)
		if err != nil || !fi.Mode().IsRegular() || size != anySize && fi.Size() != size || max > 0 && fi.Size() > max {
			return nil, "", refused("the copy of its registry's image lacks the blob %s", digest)
		}
		f, err := os.Open(path)
		if err != nil {
			return nil, "", err
		}
		defer f.Close()
		h := sha256.New()
		var kept bytes.Buffer
		w := io.Writer(h)
		if max > 0 {
			w = io.MultiWriter(h, &kept)
		}
		r := io.TeeReader(f, w)
		content := ""
		if unpack != notALayer {
			if content, err = layerContent(r, unpack == compressedLayer); err != nil {
				return nil, "", refused("the layer %s of the copy does not unpack: %w", digest, err)
			}
		}
		// What the decompressor left unread is the blob's too.
		if _, err := io.Copy(io.Discard, r); err != nil {
			return nil, "", err
		}
		if "sha256:"+hex.EncodeToString(h.Sum(nil)) != digest {
			return nil, "", refused("the blob %s of the copy is not its hash", digest)
		}
		return kept.Bytes(), content, nil
	}
	data, _, err = blob(m, anySize, maxManifest, notALayer)
	if err != nil {
		return nil, "", err
	}
	var manifest layoutManifest
	if json.Unmarshal(data, &manifest) != nil || len(manifest.Manifests) > 0 || manifest.Config == nil {
		return nil, "", refused("%s is no image manifest", m)
	}
	config, _, err := blob(manifest.Config.Digest, manifest.Config.Size, maxConfig, notALayer)
	if err != nil {
		return nil, "", err
	}
	// As containerd reads it (encoding/json, its own image config's shape).
	var image struct {
		RootFS struct {
			DiffIDs []string `json:"diff_ids"`
		} `json:"rootfs"`
	}
	if err := json.Unmarshal(config, &image); err != nil {
		return nil, "", refused("%s's config is no image config", m)
	}
	if len(image.RootFS.DiffIDs) != len(manifest.Layers) {
		return nil, "", refused("%s names %d layers and its config %d", m, len(manifest.Layers), len(image.RootFS.DiffIDs))
	}
	blobs := []string{m, manifest.Config.Digest}
	// A blob named twice is read as each kind it is named (containerd reads each position by
	// its own media type), once each.
	type read struct {
		digest string
		as     layerRead
	}
	contents := map[read]string{}
	for i, l := range manifest.Layers {
		compressed, ok := layerKinds[l.MediaType]
		if !ok {
			return nil, "", refused("the layer %s is of a kind the door does not take: %q", l.Digest, l.MediaType)
		}
		key := read{l.Digest, plainLayer}
		if compressed {
			key.as = compressedLayer
		}
		content, seen := contents[key]
		if !seen {
			var err error
			if _, content, err = blob(l.Digest, l.Size, 0, key.as); err != nil {
				return nil, "", err
			}
			contents[key] = content
			if !slices.Contains(blobs, l.Digest) {
				blobs = append(blobs, l.Digest)
			}
		}
		if content != image.RootFS.DiffIDs[i] {
			return nil, "", refused("the layer %s is not the content its config names (%s): it unpacks to %s", l.Digest, image.RootFS.DiffIDs[i], content)
		}
	}
	mediaType := manifest.MediaType
	if mediaType == "" {
		mediaType = "application/vnd.oci.image.manifest.v1+json"
	}
	return blobs, mediaType, nil
}

// loadImage loads the image m of pinned from the layout at dir into Docker's store: a tar the
// door writes itself, its own oci-layout and index.json, naming m alone by its canonical name
// (images.Canonical: a familiar one loads with no registry digest), and the blobs checkLayout
// hashed, nothing else of the directory. A load succeeded only when it exits 0 and says
// exactly one line, `Loaded image: ` and the familiar name: docker load exits 0 when a blob is
// missing, its unpacking failed said on stdout.
func (s *doorSide) loadImage(run func(*exec.Cmd, string) error, pinned, m, mediaType, dir string, blobs []string) error {
	size := func(digest string) int64 {
		fi, err := os.Stat(filepath.Join(dir, "blobs", "sha256", strings.TrimPrefix(digest, "sha256:")))
		if err != nil {
			return 0
		}
		return fi.Size()
	}
	index, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"manifests": []map[string]any{{
			"mediaType":   mediaType,
			"digest":      m,
			"size":        size(m),
			"annotations": map[string]string{"io.containerd.image.name": images.Canonical(pinned)},
		}},
	})
	if err != nil {
		return err
	}
	r, w := io.Pipe()
	go func() { w.CloseWithError(writeLayout(w, dir, index, blobs)) }()
	var out, said bytes.Buffer
	c := s.docker("load")
	c.Stdin, c.Stdout, c.Stderr = r, &out, &said
	err = run(c, "loading the image")
	r.Close()
	want := "Loaded image: " + images.Familiar(pinned)
	if err != nil || strings.TrimSpace(out.String()) != want {
		s.stderr().Write(said.Bytes())
		s.stderr().Write(out.Bytes())
		return waitOr(err, errors.New("its image did not load"))
	}
	return nil
}

// writeLayout writes a tar of an OCI layout to w: oci-layout, index and the blobs, streamed
// from dir, each once.
func writeLayout(w io.Writer, dir string, index []byte, blobs []string) error {
	t := tar.NewWriter(w)
	file := func(name string, size int64, r io.Reader) error {
		if err := t.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: size, Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		_, err := io.Copy(t, r)
		return err
	}
	layout := []byte(`{"imageLayoutVersion":"1.0.0"}`)
	if err := file("oci-layout", int64(len(layout)), bytes.NewReader(layout)); err != nil {
		return err
	}
	if err := file("index.json", int64(len(index)), bytes.NewReader(index)); err != nil {
		return err
	}
	for _, d := range blobs {
		name := "blobs/sha256/" + strings.TrimPrefix(d, "sha256:")
		if err := func() error {
			f, err := os.Open(filepath.Join(dir, name))
			if err != nil {
				return err
			}
			defer f.Close()
			fi, err := f.Stat()
			if err != nil {
				return err
			}
			return file(name, fi.Size(), f)
		}(); err != nil {
			return err
		}
	}
	return t.Close()
}

// recordHeld records the claim of ref, its image held (hold) by its digest m, as record does,
// a load's (load) or a skip's: one whose record fails claimed nothing, and its hold goes with
// it, else the hold would make the image the project's (OwnRef) with no claim recorded.
func (s *doorSide) recordHeld(pinned, m, ref string, load bool) error {
	err := s.record(m, ref, load)
	if err != nil {
		_ = s.docker("image", "rm", images.ClaimHold(images.RepoOf(pinned), s.policy.Project, m)).Run()
	}
	return err
}

// record records ref's claim on the image id in this project's record of claimed images
// (Policy.ImagesFile), under the record's lock: the id, for a load (load), and ref's name
// moved onto its line from any other (recordedName), for what the door reads that name by
// after (door.Policy.ImageRef). A skip (not load) writes only a name that moved, and never
// puts back an id a failed load dropped meanwhile (unrecord), which no later claim may skip
// onto: that refuses the claim for now (forNow), the next one loading it again.
func (s *doorSide) record(id, ref string, load bool) error {
	name := recordedName(ref, id)
	if !load && (name == "" || s.policy.Names[name] == id) {
		return nil
	}
	err := s.lockedRecord(func(lines []claimed) ([]claimed, error) {
		for i := range lines {
			lines[i].names = slices.DeleteFunc(lines[i].names, func(n string) bool { return n == name })
		}
		i := slices.IndexFunc(lines, func(l claimed) bool { return l.id == id })
		if i < 0 {
			if !load {
				return nil, forNow{fmt.Errorf("refused: %s: a load that failed dropped its claim meanwhile", ref)}
			}
			lines, i = append(lines, claimed{id: id}), len(lines)
		}
		if name != "" {
			lines[i].names = append(lines[i].names, name)
		}
		return lines, nil
	})
	if err != nil {
		return err
	}
	if !slices.Contains(s.policy.Images, id) {
		s.policy.Images = append(s.policy.Images, id)
	}
	if name != "" {
		if s.policy.Names == nil {
			s.policy.Names = map[string]string{}
		}
		s.policy.Names[name] = id
	}
	return nil
}

// recordedName is the name a claim of ref landing on the image id records (images.Familiar,
// "" for none): a plain name, or a reference by an index's digest, which no image here goes by
// once the claim loaded the platform's entry, its tag dropped; never one by id's own digest,
// nor an id, which name the image already. An index's entry for the platform is a function of
// the index's bytes, which its digest fixes and the claim checked, and of the daemon's
// platform, so it never goes stale.
func recordedName(ref, id string) string {
	if !images.Pinned(ref) {
		return images.Familiar(ref)
	}
	if _, digest, ok := strings.Cut(ref, "@"); ok && digest != id {
		return images.Familiar(ref)
	}
	return ""
}

// unrecord drops id from this project's claimed images, the names on its line with it, under
// the record's lock: a failed load leaves the name it loaded, which a skip would otherwise take
// for the image claimed.
func (s *doorSide) unrecord(id string) error {
	s.policy.Images = slices.DeleteFunc(s.policy.Images, func(i string) bool { return i == id })
	maps.DeleteFunc(s.policy.Names, func(_, i string) bool { return i == id })
	return s.lockedRecord(func(lines []claimed) ([]claimed, error) {
		return slices.DeleteFunc(lines, func(l claimed) bool { return l.id == id }), nil
	})
}

// lockedRecord edits the project's record of claimed images under a flock beside it, written to
// a file beside it and renamed over it, so a concurrent claim's line is never lost.
func (s *doorSide) lockedRecord(edit func([]claimed) ([]claimed, error)) error {
	file := s.policy.ImagesFile()
	return s.whileAUser(func() error { return writeRecord(file, edit) })
}

// whileAUser runs write, what the door keeps for its user (its logins, its record), under the
// record's lock and only while the user is as the request found it (stillAsked): --project-users remove empties
// its keys, then takes that lock to remove what was kept, so a request past its sudo before
// the removal writes none of it back after.
func (s *doorSide) whileAUser(write func() error) error {
	file := s.policy.ImagesFile()
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	lock, err := recordLock(cmp.Or(s.log, report.Default()), s.policy.Project, file, s.bound)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := s.stillAsked(); err != nil {
		return fmt.Errorf("refused: %w", err)
	}
	return write()
}

// recordLock takes the lock beside record, project's record of claimed images
// (door.ImagesFileOf), exclusive, its wait said and bounded (waitBound, or what is left of
// bound, a judge's), again where the path is when it was removed meanwhile (takeLock): the door
// writes what it keeps for its user under it (whileAUser), and a removal takes it to remove
// that, the lock's file last (removeKept), so its wait's words are held while it is held
// (takeHeldLock). Its wait names the project, never the path, which is in the door's space: the
// project user is told it (waitLine).
func recordLock(log *report.Logger, project, record string, bound *sharedBound) (*heldLock, error) {
	return takeHeldLock(context.Background(), record+".lock", syscall.LOCK_EX, boundedWait{what: "another edit of " + project + "'s claimed images", bound: bound.within(waitBound)}, log)
}

// writeRecord writes file, a record of claimed images, as edit makes it, by rename, and nothing
// when edit fails.
func writeRecord(file string, edit func([]claimed) ([]claimed, error)) error {
	lines, err := edit(claimLines(file))
	if err != nil {
		return err
	}
	var data strings.Builder
	for _, l := range lines {
		data.WriteString(strings.Join(append([]string{l.id}, l.names...), "\t") + "\n")
	}
	tmp := file + ".tmp"
	if err := os.WriteFile(tmp, []byte(data.String()), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, file)
}
