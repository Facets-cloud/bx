package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Facets-cloud/bx/internal/browser"
	"github.com/Facets-cloud/bx/internal/daemon"
	"github.com/Facets-cloud/bx/internal/exit"
	"github.com/Facets-cloud/bx/plugin"
)

// skillMD is the agent skill; the plugin ships the same file.
var skillMD = plugin.SkillMD

// skillTargets lists where the skill goes: one path per agent harness
// whose config home exists. Claude Code is left out when the bx plugin is
// installed there, since the plugin brings the skill.
func skillTargets() []string {
	home, _ := os.UserHomeDir()
	var out []string
	for _, h := range []string{".claude", ".codex"} {
		if h == ".claude" && claudePluginInstalled(home) {
			continue
		}
		if fi, err := os.Stat(filepath.Join(home, h)); err == nil && fi.IsDir() {
			out = append(out, filepath.Join(home, h, "skills", "bx", "SKILL.md"))
		}
	}
	return out
}

// claudePluginInstalled reports whether Claude Code has a bx plugin, either
// bx (the MCP server) or bx-cli (the command); both bring the skill.
func claudePluginInstalled(home string) bool {
	b, err := os.ReadFile(filepath.Join(home, ".claude", "plugins", "installed_plugins.json"))
	if err != nil {
		return false
	}
	var f struct {
		Plugins map[string]json.RawMessage `json:"plugins"`
	}
	if json.Unmarshal(b, &f) != nil {
		return false
	}
	_, mcp := f.Plugins["bx@bx"]
	_, cli := f.Plugins["bx-cli@bx"]
	return mcp || cli
}

func cmdSkillInstall(e env) error {
	targets := skillTargets()
	home, _ := os.UserHomeDir()
	if len(targets) == 0 && claudePluginInstalled(home) {
		e.o.done("the bx plugin for Claude Code already brings the skill")
		return nil
	}
	if len(targets) == 0 {
		return exit.New(exit.User, "found neither ~/.claude nor ~/.codex; install Claude Code or Codex first")
	}
	for _, t := range targets {
		if err := writeSkill(t); err != nil {
			return exit.New(exit.User, "install the skill at %s: %v", t, err)
		}
	}
	switch {
	case e.o.quiet:
	case e.o.json:
		e.o.printJSON(map[string]any{"installed": targets})
	default:
		for _, t := range targets {
			fmt.Fprintln(e.o.w, "installed", t)
		}
	}
	return nil
}

type check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
	code   int
}

func cmdDoctor(e env) error {
	var cs []check
	add := func(name string, err error, okDetail string) {
		c := check{Name: name, OK: err == nil, Detail: okDetail}
		if err != nil {
			c.Detail, c.code = err.Error(), exit.CodeOf(err)
		}
		cs = append(cs, c)
	}
	_, err := os.Stat(e.b.App)
	add("browser installed", wrapNotFound(err, e.b.Label), e.b.App)
	ps, err := e.b.Profiles()
	add("profiles readable", err, fmt.Sprintf("%d profiles", len(ps)))
	if e.b.Agent {
		// bx launch runs it with DevTools on a pipe held by the daemon.
		err = nil
		if !e.b.Running() {
			err = exit.New(exit.User, "%s is not running: start it with bx launch --browser %s", e.b.Label, e.b.Name)
		}
		add("agent browser running", err, "DevTools on bx's private pipe")
	} else {
		_, err = e.b.WSURL()
		add("remote debugging on", err, "DevToolsActivePort found")
	}
	if !e.mcp { // MCP clients don't use the skill
		add("skill installed", skillInstalled(), "up to date")
	}
	running := "no; the next command starts it"
	if daemon.Running(e.b.Name) {
		running = "yes"
	}
	cs = append(cs, check{Name: "background connection", OK: true, Detail: running})
	cs = append(cs, versionCheck())
	return reportChecks(e.o, cs)
}

// versionCheck reports whether a newer release exists. An update is
// advice, not a failure, so the check always passes.
func versionCheck() check {
	c := check{Name: "bx version", OK: true}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	latest, err := latestRelease(ctx)
	switch {
	case err != nil:
		c.Detail = Version + " (could not check for updates: " + err.Error() + ")"
	case newer(latest, Version):
		c.Detail = fmt.Sprintf("%s; %s is available: %s", Version, latest, updateHint())
	default:
		c.Detail = Version + " (latest is " + latest + ")"
	}
	return c
}

func wrapNotFound(err error, label string) error {
	if err != nil {
		return exit.New(exit.Upstream, "%s is not installed in /Applications; if you use another browser, run bx use <name> (%s) or pass --browser",
			label, strings.Join(browser.Names(), ", "))
	}
	return nil
}

func skillInstalled() error {
	for _, t := range skillTargets() {
		b, err := os.ReadFile(t)
		if err != nil || string(b) != string(skillMD) {
			return exit.New(exit.User, "%s is missing or out of date: run bx skill install", t)
		}
	}
	return nil
}

// reportChecks prints the checks and fails with the first failure's code.
func reportChecks(o out, cs []check) error {
	if o.json {
		o.printJSON(cs)
	} else {
		var rows [][]string
		for _, c := range cs {
			mark := "ok"
			if !c.OK {
				mark = "FAIL"
			}
			rows = append(rows, []string{mark, c.Name, c.Detail})
		}
		o.table([]string{"", "CHECK", "DETAIL"}, rows)
	}
	for _, c := range cs {
		if !c.OK {
			return &exit.Error{Code: c.code, Msg: "doctor found a problem: " + c.Name}
		}
	}
	return nil
}

// cmdUpdate installs the latest release when it is newer than this binary.
// With --check it only reports.
func cmdUpdate(e env) error {
	if viaNPM() && !e.a.has("check") {
		// npm owns this binary; replacing it in place would confuse npm.
		e.o.done("bx came from npm: npx -y " + npmPackage + " runs the latest, or run npm i -g " + npmPackage + "@latest")
		return nil
	}
	if viaMCPB() && !e.a.has("check") {
		e.o.done("bx runs inside Claude Desktop's bx extension; to update it, " + updateHint())
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	latest, err := latestRelease(ctx)
	if err != nil {
		return exit.New(exit.Upstream, "%v", err)
	}
	available := newer(latest, Version) || Version == "dev"
	if e.a.has("check") {
		if e.o.json {
			e.o.printJSON(map[string]any{"current": Version, "latest": latest, "update_available": available})
		} else {
			fmt.Fprintf(e.o.w, "current %s, latest %s\n", Version, latest)
		}
		return nil
	}
	if !available {
		e.o.done("bx " + Version + " is up to date")
		return nil
	}
	return install(e, latest)
}

// install replaces this binary with release tag (verified against the
// release's checksums), reinstalls the skill with the new binary, and stops
// the daemon so the next command runs the new code.
func install(e env, tag string) error {
	self, err := os.Executable()
	if err == nil {
		self, err = filepath.EvalSymlinks(self)
	}
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	bin, err := fetchBinary(ctx, tag, fmt.Sprintf("bx_darwin_%s.tar.gz", runtime.GOARCH))
	if err != nil {
		return exit.New(exit.Upstream, "%v", err)
	}
	// Write next to the old binary, then rename: the swap is atomic.
	tmp, err := os.CreateTemp(filepath.Dir(self), ".bx-update-")
	if err != nil {
		return exit.New(exit.User, "cannot write next to %s: %v", self, err)
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(bin)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), 0o755)
	}
	if err == nil {
		err = os.Rename(tmp.Name(), self)
	}
	if err != nil {
		return exit.New(exit.User, "replace %s: %v", self, err)
	}
	if out, err := exec.Command(self, "skill", "update", "-q").CombinedOutput(); err != nil {
		return exit.New(exit.Upstream, "reinstall skill: %v: %s", err, out)
	}
	// The running daemon keeps its browser connection, so the browser does
	// not ask to Allow again; it switches to the new code when it next
	// starts (browser restart, or bx stop).
	e.o.done("updated to " + tag + "; the open browser connection keeps running the old version until the browser restarts or you run bx stop")
	return nil
}
