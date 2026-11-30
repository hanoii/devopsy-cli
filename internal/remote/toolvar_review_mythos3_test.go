package remote

import "testing"

// BUG (review, mythos3): names another server's .env still sets here that run code, or write a
// file, as this server's user in the tools a step or a capability commonly runs, beside the
// ones ToolVar knows. Run on a throwaway machine, each alone in a plain user's environment:
// OPENSSL_CONF (a provider's module, loaded by curl and by ssh itself), PYTHONUSERBASE (a
// .pth of the user site, at every python3 start, where PYTHONPATH is listed), GIT_EXTERNAL_DIFF
// (git diff runs it, where GIT_SSH_COMMAND is listed) and CURL_HOME (a .curlrc whose output =
// writes the answer where it says). The others are each tool's documented hook of the same
// kind: a config file or a program it names.
func TestReviewMythos3ToolVarsThatStillRunCode(t *testing.T) {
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
