package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// copyRefusals are buildx 0.37.2's words for a claim's copy (imagetools create, copyImage) from
// a registry that served the manifest and then refused its blob, captured from a registry on
// the loopback (TestReview2BuildxCopySaysABlobsRefusal): the copy's frame is
// "httpReadSeeker: failed open: " before the status, never the read's.
var copyRefusals = map[string]string{
	"401": "ERROR: httpReadSeeker: failed open: unexpected status from GET request to http://127.0.0.1:5000/v2/shop/web/blobs/sha256:" + strings.Repeat("a", 64) + ": 401 Unauthorized\ndenied: no\n",
	"403": "ERROR: httpReadSeeker: failed open: unexpected status from GET request to http://127.0.0.1:5000/v2/shop/web/blobs/sha256:" + strings.Repeat("a", 64) + ": 403 Forbidden\ndenied: no\n",
}

// BUG (review 2): refusalFrame holds only the read's frames (imagetools inspect), so a copy
// whose registry refuses the project's logins a blob (a 401, a 403) reads as a registry that
// could not be reached or failed (errUntold, doorCouldNotTell, `failed`), and copyImage's own
// refusal, "its registry did not serve the image to this project's logins", is never said for
// the case it names. Before the branch every failed copy was that refusal.
func TestReview2CopysBlobRefusalIsARefusal(t *testing.T) {
	t.Parallel()
	refused := registryFailed(errors.New("its registry did not serve the image to this project's logins"))
	for name, said := range copyRefusals {
		if k := doorKindOf(registryError([]byte(said), refused)); k != refusedToFix {
			t.Errorf("a copy's blob refused with %s: read as kind %d, want %d (refused)", name, k, refusedToFix)
		}
	}
}

// The words copyRefusals holds are buildx's own: a registry on this machine's loopback serves a
// manifest and refuses its config's blob with each status, and buildx imagetools create copies
// it into an OCI layout in a temporary directory (in the client: nothing of Docker's changes),
// as copyImage does. It runs the real Docker, so only when DEVOPSY_TEST_BUILDX is set.
func TestReview2BuildxCopySaysABlobsRefusal(t *testing.T) {
	t.Parallel()
	if os.Getenv("DEVOPSY_TEST_BUILDX") == "" {
		t.Skip("DEVOPSY_TEST_BUILDX is not set")
	}
	config := []byte(`{"architecture":"amd64","os":"linux","rootfs":{"type":"layers","diff_ids":[]}}`)
	sum := sha256.Sum256(config)
	manifest := []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"sha256:%s","size":%d},"layers":[]}`, hex.EncodeToString(sum[:]), len(config)))
	digest := digestOf(manifest)
	for name := range copyRefusals {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			code, _ := strconv.Atoi(name)
			registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.Contains(r.URL.Path, "/manifests/"):
					w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
					w.Header().Set("Docker-Content-Digest", digest)
					w.Header().Set("Content-Length", strconv.Itoa(len(manifest)))
					if r.Method != http.MethodHead {
						w.Write(manifest)
					}
				case strings.Contains(r.URL.Path, "/blobs/"):
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(code)
					fmt.Fprint(w, `{"errors":[{"code":"DENIED","message":"no"}]}`)
				}
			}))
			defer registry.Close()
			dir := t.TempDir()
			cmd := exec.Command("docker", "buildx", "imagetools", "create", "--prefer-index=false", "--tag", "oci-layout://"+dir+":claim", strings.TrimPrefix(registry.URL, "http://")+"/shop/web@"+digest)
			said, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatal("the copy from a registry that refuses its blob passed")
			}
			if !strings.HasPrefix(string(said), "ERROR: httpReadSeeker: failed open: unexpected status from GET request to ") {
				t.Fatalf("buildx says a blob's refusal otherwise than copyRefusals has it:\n%s", said)
			}
			refused := registryFailed(errors.New("its registry did not serve the image to this project's logins"))
			if k := doorKindOf(registryError(said, refused)); k != refusedToFix {
				t.Errorf("read as kind %d, want %d (refused), buildx saying:\n%s", k, refusedToFix, said)
			}
		})
	}
}

// BUG (review 2): --images restore is a check a rollback's script runs before its switch
// (img_checked restore, read by fr_checked, remote.CheckRefusedExit's list names it), and it
// lists the release through a devopsy of its own as --images check does, but it exits 1 for
// every failure but the rebuild's and its own refusal: a project user's rollback whose listing's
// load the door refused, or whose wait for the uids ran out, ends `failed` where --images check
// on the same load ends `refused` or `busy` (kindExit). The branch's rule is that every check
// exits by its load's kind.
func TestReview2ImagesRestoreExitsByItsLoadsKind(t *testing.T) {
	t.Parallel()
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this user reaches Docker's socket: its docker is no door")
	}
	base, rel, env, exit := loadRefusedBy(t)
	// The release the rollback leaves, as its listing has it.
	from := filepath.Join(base, "releases", "2")
	write(t, filepath.Join(from, images.ListFile), "busybox:1.37\tsha256:"+strings.Repeat("1", 64)+"\tweb\n", 0o644)
	for _, c := range []struct{ door, want int }{
		{doorAskRefused, remote.CheckRefusedExit},
		{doorWaitRanOut, remote.LockGaveUpExit},
	} {
		write(t, exit, strconv.Itoa(c.door)+"\n", 0o644)
		out, got := runDevopsy(t, filepath.Join(rel, remote.CodeDir), env, "--images", "--name", "shop-prod", "restore", rel, from)
		if got != c.want {
			t.Errorf("--images restore, the door's exit %d for its listing's load: exit %d, want %d, said:\n%s", c.door, got, c.want, out)
		}
	}
}

// images.LoadKindEnv is the listing's devopsy's alone (takeLoadKind): nothing it runs gets it,
// neither the env capability (the project's code) nor compose, so no nested devopsy writes
// another load's kind into the listing's file; and the file holds a kind only for a load that
// failed, never for compose's own failure past a load that passed, whose exit stays compose's.
// It passes on the branch: it keeps true what takeLoadKind and tellLoadKind promise, which no
// test checked.
func TestReview2LoadKindReachesNothingItRuns(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	project := filepath.Join(dir, "project")
	write(t, filepath.Join(project, ".devopsy", "compose.yaml"), "services: {}\n", 0o644)
	write(t, filepath.Join(project, ".devopsy", "capabilities", "env", "compute"),
		"#!/bin/sh\necho \"${"+images.LoadKindEnv+":-}\" >"+dir+"/capability\n[ ! -f "+dir+"/fail ] || exit 1\necho SITE=x\n", 0o755)
	bin := filepath.Join(dir, "bin")
	write(t, filepath.Join(bin, "docker"), "#!/bin/sh\necho \"${"+images.LoadKindEnv+":-}\" >"+dir+"/compose\nexit 7\n", 0o755)
	kind := filepath.Join(dir, "kind")
	write(t, kind, "", 0o600)
	env := []string{"PATH=" + bin + ":/usr/bin:/bin", images.LoadKindEnv + "=" + kind}
	out, code := runDevopsy(t, project, env, "--", "config")
	if code != 7 || readString(kind) != "" {
		t.Errorf("compose failing past a load that passed: exit %d (want compose's 7), the kind file %q, said:\n%s", code, readString(kind), out)
	}
	for _, what := range []string{"capability", "compose"} {
		if got := readString(filepath.Join(dir, what)); got != "\n" {
			t.Errorf("the %s got %s=%q", what, images.LoadKindEnv, got)
		}
	}
	// A load that fails (the env capability's) writes its kind: what kept it from telling.
	write(t, filepath.Join(dir, "fail"), "", 0o644)
	if out, code := runDevopsy(t, project, env, "--", "config"); code != 1 || readString(kind) != strconv.Itoa(doorCouldNotTell) {
		t.Errorf("a load that failed: exit %d, the kind file %q, said:\n%s", code, readString(kind), out)
	}
}
