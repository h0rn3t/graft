package hosts

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestOpencodePluginTemplate(t *testing.T) {
	plugin := OpencodePlugin()
	for _, want := range []string{
		opencodePluginMarker, `"session.created"`, `"session.idle"`, `"tool.execute.after"`, `ctx.tool.hook("execute.after"`,
		`graftHook("session-start"`, `graftHook("tool-savings"`, `graftHook("stop"`, `graft_host: "opencode"`,
		"experimental.chat.system.transform", "session\\.execution\\.", "export default { id: \"graft\", server, setup }",
	} {
		if !strings.Contains(plugin, want) {
			t.Errorf("OpencodePlugin() lacks %q", want)
		}
	}
	if !strings.HasPrefix(plugin, opencodePluginMarker) {
		t.Errorf("OpencodePlugin() does not start with the ownership marker")
	}
	bun, err := exec.LookPath("bun")
	if err != nil {
		t.Skip("bun not installed: the template's syntax is not checked")
	}
	path := filepath.Join(t.TempDir(), "graft.ts")
	writeTestFile(t, path, plugin)
	if out, err := exec.CommandContext(t.Context(), bun, "build", "--no-bundle", path).CombinedOutput(); err != nil { //nolint:gosec // G204: fixed program, test file path
		t.Errorf("bun build --no-bundle graft.ts error = %v\n%s", err, out)
	}
}

func TestOpencodePluginWiring(t *testing.T) {
	repo, home := t.TempDir(), t.TempDir()
	plugin := opencodePluginPath(repo)
	if got := OpencodePluginTargets(repo, home); got != nil {
		t.Fatalf("OpencodePluginTargets(no opencode) = %+v, want none", got)
	}
	if err := os.MkdirAll(filepath.Join(home, ".config", "opencode"), 0o750); err != nil {
		t.Fatal(err)
	}
	var planned []string
	for _, write := range SelectedWrites(PlanInit(repo, home, binLaunch, []string{"agents"}), []string{"agents"}) {
		planned = append(planned, write.Path)
	}
	if !slices.Contains(planned, filepath.Join(repo, "opencode.json")) || !slices.Contains(planned, plugin) {
		t.Errorf("PlanInit(agents) paths = %q, want opencode.json and the plugin", planned)
	}

	env := Env{Home: home, Binary: "/opt/graft", Launch: binLaunch}
	if _, err := RunHostsInit(repo, env, InitOptions{Agents: []string{"agents"}, MCP: true}); err != nil {
		t.Fatalf("RunHostsInit(--no-hooks) error = %v", err)
	}
	if _, err := os.Stat(plugin); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("plugin after init --no-hooks: stat error = %v, want not exist", err)
	}
	for i, want := range []WriteAction{ActionCreated, ActionUnchanged} {
		result, err := RunHostsInit(repo, env, InitOptions{Agents: []string{"agents"}, MCP: true, Hooks: true})
		if err != nil {
			t.Fatalf("RunHostsInit() error = %v", err)
		}
		k := slices.IndexFunc(result.Hooks, func(write ConfigWrite) bool { return write.ID == "opencode-plugin" })
		if k < 0 || result.Hooks[k].Action != want {
			t.Errorf("RunHostsInit() run %d plugin write = %+v, want %s", i+1, result.Hooks, want)
		}
	}
	if got := readTestFile(t, plugin); got != OpencodePlugin() {
		t.Errorf("plugin content differs from the template")
	}

	Retract(repo, env, RetractOptions{Apply: true})
	if _, err := os.Stat(filepath.Join(repo, ".opencode")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf(".opencode after uninstall: stat error = %v, want removed", err)
	}
}

func TestOpencodePluginUninstallKeepsForeignFile(t *testing.T) {
	repo, home := t.TempDir(), t.TempDir()
	plugin := opencodePluginPath(repo)
	writeTestFile(t, plugin, "export default {}\n")
	Retract(repo, Env{Home: home, Binary: "/opt/graft", Launch: binLaunch}, RetractOptions{Apply: true})
	if got := readTestFile(t, plugin); got != "export default {}\n" {
		t.Errorf("foreign graft.ts after uninstall = %q, want it kept", got)
	}
}

// TestOpencodePluginContext runs the generated plugin under bun with fake
// opencode 1.x and 2.x hosts, once with a fake graft binary that logs its
// calls and once with no graft on PATH.
func TestOpencodePluginContext(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake graft binary is a shell script")
	}
	bun, err := exec.LookPath("bun")
	if err != nil {
		t.Skip("bun not installed: the plugin is not executed")
	}
	m := regexp.MustCompile("(?s)const GUIDE = `(.*?)`;").FindStringSubmatch(OpencodePlugin())
	if m == nil {
		t.Fatal("OpencodePlugin() has no GUIDE template literal")
	}
	guide, part := m[1], "part:"+m[1]
	driver, err := filepath.Abs(filepath.Join("testdata", "opencode_plugin_driver.ts"))
	if err != nil {
		t.Fatal(err)
	}
	// run executes the driver with only bin on PATH and returns its scenarios.
	run := func(t *testing.T, fakeGraft bool) map[string][]string {
		t.Helper()
		dir := t.TempDir()
		log, bin := filepath.Join(dir, "calls.log"), filepath.Join(dir, "bin")
		writeTestFile(t, log, "")
		if fakeGraft {
			writeTestFile(t, filepath.Join(bin, "graft"), `#!/bin/sh
echo "$2" >> "`+log+`"
cat > /dev/null
[ "$2" = session-start ] && echo '{"hookSpecificOutput":{"additionalContext":"learned facts"}}'
exit 0
`)
			if err := os.Chmod(filepath.Join(bin, "graft"), 0o755); err != nil { //nolint:gosec // G302: the fake binary must be executable
				t.Fatal(err)
			}
		}
		plugin := filepath.Join(dir, "graft.ts")
		writeTestFile(t, plugin, OpencodePlugin())
		cmd := exec.CommandContext(t.Context(), bun, "run", driver, plugin, log) //nolint:gosec // G204: fixed program, test paths
		cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool {
			return strings.HasPrefix(kv, "GRAFT_NO_MICROSKILLS=") || strings.HasPrefix(kv, "PATH=")
		})
		cmd.Env = append(cmd.Env, "PATH="+bin)
		raw, err := cmd.Output()
		if err != nil {
			t.Fatalf("bun run driver error = %v\n%s", err, raw)
		}
		var got map[string][]string
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("driver output %q: %v", raw, err)
		}
		return got
	}
	check := func(t *testing.T, got, want map[string][]string) {
		t.Helper()
		for key, w := range want {
			if !slices.Equal(got[key], w) {
				t.Errorf("%s = %q, want %q", key, got[key], w)
			}
		}
	}

	t.Run("graft", func(t *testing.T) {
		check(t, run(t, true), map[string][]string{
			"v1Startup":      nil,
			"v1Repeated":     {"host prompt", guide},
			"v1Facts":        {"host prompt", guide, "learned facts"},
			"v1Parallel":     {guide},
			"v1Calls":        {"session-start", "tool-savings", "stop"},
			"v2Startup":      nil,
			"v2Hooks":        {"context", "prompt", "tool.execute.after"},
			"v2CodeMode":     {"part:host prompt", part},
			"v2Native":       {"part:host prompt", part},
			"v2NoGraft":      {"part:host prompt"},
			"v2UnknownTools": {"part:host prompt", part},
			"v2Facts":        {"part:host prompt", part, "part:learned facts"},
			"v2Parallel":     {"part:host prompt", part},
			"v2Calls":        {"session-start", "tool-savings", "stop"},
		})
	})
	t.Run("no graft binary", func(t *testing.T) {
		check(t, run(t, false), map[string][]string{
			"v1Facts":   {"host prompt", guide},
			"v1Calls":   nil,
			"v2Facts":   {"part:host prompt", part},
			"v2Calls":   nil,
			"v2NoGraft": {"part:host prompt"},
		})
	})
}
