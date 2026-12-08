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
	"strconv"
	"strings"
	"testing"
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
