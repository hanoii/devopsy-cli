package remote

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// ToolVar takes the names a tool on the host reads from its own environment, so neither a
// parent's .env nor an inherited variable reaches what devopsy runs as the child's user with
// one:
//
//   - SHELLOPTS, BASHOPTS and PS4: bash takes its options from the first two and expands PS4
//     at every traced command, so SHELLOPTS=xtrace with a command substitution in PS4 runs
//     that command in every bash script run with the variables (a project command, a
//     capability, a step on the host), as BASH_ENV, which the list holds, would (run below);
//   - the proxies and Go's certificate files, which the docker CLI, compose, buildx and their
//     registry clients read: a parent names the proxy the child's registry traffic goes
//     through, and with SSL_CERT_FILE or SSL_CERT_DIR (a file in the synced data) the
//     authorities it trusts, the child's registry logins with it;
//   - what a credential helper the child's docker config names reads (AWS_CONFIG_FILE, whose
//     credential_process is a command), and glibc's own list beside LD_*.
//
// And never a project's own (an app's AWS_ACCESS_KEY_ID, a GIT_REPO or SSH_KEY_NAME of its own,
// what a child inherits for its host commands): copying those is the feature.
func TestToolVarNames(t *testing.T) {
	t.Parallel()
	for _, name := range []string{
		"SHELLOPTS", "BASHOPTS", "PS4", "CDPATH", "GLOBIGNORE",
		"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "all_proxy", "no_proxy",
		"SSL_CERT_FILE", "SSL_CERT_DIR",
		"AWS_CONFIG_FILE", "AWS_SHARED_CREDENTIALS_FILE",
		"GCONV_PATH", "LOCPATH", "NLSPATH", "HOSTALIASES", "RES_OPTIONS", "LOCALDOMAIN", "TZDIR", "MALLOC_TRACE",
		"OTEL_EXPORTER_OTLP_ENDPOINT",
	} {
		if !ToolVar(name) {
			t.Errorf("%s is no tool's variable to ToolVar: another server sets it for what devopsy runs as this one's user", name)
		}
	}
	for _, name := range []string{"AWS_ACCESS_KEY_ID", "AWS_REGION", "GIT_REPO", "SSH_KEY_NAME", "XDG_APP", "DATA_DATABASE", "SITE_BASIC_AUTH", "PROXY_DOMAINS"} {
		if ToolVar(name) {
			t.Errorf("%s is a project's own, taken for a tool's", name)
		}
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		return
	}
	proof := filepath.Join(t.TempDir(), "ran")
	vars := map[string]string{"SHELLOPTS": "xtrace", "PS4": "$(touch " + Quote(proof) + ")"}
	c := exec.Command(bash, "-c", ":")
	c.Env = os.Environ()
	for k, v := range vars {
		if !ToolVar(k) {
			c.Env = append(c.Env, k+"="+v)
		}
	}
	_ = c.Run()
	if _, err := os.Stat(proof); err == nil {
		t.Errorf("a bash script run with the variables ToolVar lets through ran another server's command")
	}
}

// Names another server's .env could set that run code, or write a file, as this server's user
// in the tools a step or a capability commonly runs (OPENSSL_CONF's provider, PYTHONUSERBASE's
// .pth, GIT_EXTERNAL_DIFF, CURL_HOME's .curlrc; each tool's documented config or program) are
// ToolVar's: a list of names known, kept growing until whose names cross servers is decided.
func TestToolVarRunsNoCode(t *testing.T) {
	t.Parallel()
	for _, name := range []string{
		// Run.
		"OPENSSL_CONF", "PYTHONUSERBASE", "GIT_EXTERNAL_DIFF", "CURL_HOME",
		// Documented by their tool: wget's and zsh's startup files, git's other programs, gpg's
		// home (agent-program), D-Bus's address (unixexec:), php.ini's place, the JVM's and
		// .NET's options, make's makefiles, bundler's Gemfile, Lua's init.
		"WGETRC", "ZDOTDIR", "GIT_PAGER", "GIT_PROXY_COMMAND", "GNUPGHOME", "DBUS_SESSION_BUS_ADDRESS",
		"PHPRC", "PHP_INI_SCAN_DIR", "JAVA_TOOL_OPTIONS", "DOTNET_STARTUP_HOOKS", "MAKEFILES", "BUNDLE_GEMFILE", "LUA_INIT",
	} {
		if !ToolVar(name) {
			t.Errorf("%s comes from another server's .env into this one's steps", name)
		}
	}
}
