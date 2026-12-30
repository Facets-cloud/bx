// Package daemon holds one DevTools connection per browser in a background
// process, so the browser asks the user to Allow it once, not per command.
// The CLI talks to it over a Unix socket: one JSON request per connection,
// one JSON response back.
package daemon

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Facets-cloud/bx/internal/exit"
)

// Request is one call from the CLI to the daemon.
type Request struct {
	Op   string            `json:"op"`
	Args map[string]string `json:"args,omitempty"`

	// names maps the tab's refs to role and name as they were when the
	// request arrived, for the log; the daemon fills it in.
	names map[string]string

	// Late gets what the page did after the tab's last reply, if anything,
	// before Call returns, whether the request itself worked or not.
	Late func([]string) `json:"-"`
	// ReadsLate tells the daemon that Late is set. An older client leaves it
	// out, and gets late changes in its next action's changes, as before.
	ReadsLate bool `json:"reads_late,omitempty"`
}

// Response is the daemon's answer. Code is an exit code when Error is set,
// and Retry says whether the request can run again as it is (see retryFor).
type Response struct {
	Data  json.RawMessage `json:"data,omitempty"`
	Error string          `json:"error,omitempty"`
	Code  int             `json:"code,omitempty"`
	Since []string        `json:"since,omitempty"` // what the page did after the tab's last reply
	Retry string          `json:"retry,omitempty"`
}

// connectWait bounds how long a starting daemon may wait for the user to
// click Allow in the browser.
const connectWait = 2 * time.Minute

// Dir is where sockets, locks and logs live. It is private to the user,
// because the socket gives full control of the browser.
func Dir() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(base, "bx")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, os.Chmod(dir, 0o700)
}

func paths(browser string) (sock, lock, log string, err error) {
	dir, err := Dir()
	if err != nil {
		return "", "", "", err
	}
	p := filepath.Join(dir, browser)
	return p + ".sock", p + ".lock", p + ".log", nil
}

// Call sends req to the browser's daemon and decodes the response data
// into out (when non-nil). With start set, it starts the daemon first if
// none is running.
func Call(browser string, req Request, out any, start bool) error {
	if req.Args == nil {
		req.Args = map[string]string{}
	}
	if req.Args["session"] == "" {
		req.Args["session"] = sessionID()
	}
	if req.Args["harness"] == "" {
		req.Args["harness"], req.Args["harness_session"] = harnessSession()
	}
	if req.Args["project"] == "" {
		req.Args["project"] = projectDir()
	}
	if req.Args == nil {
		req.Args = map[string]string{}
	}
	for k, v := range howToWork() {
		req.Args[k] = v
	}
	req.ReadsLate = req.Late != nil
	sock, lock, log, err := paths(browser)
	if err != nil {
		return unsent(err)
	}
	if start {
		replaceOlder(browser, sock)
	}
	conn, err := net.Dial("unix", sock)
	if err != nil {
		if !start {
			return unsent(exit.New(exit.User, "no bx daemon is running for %s", browser))
		}
		if conn, err = startAndDial(browser, sock, lock, log); err != nil {
			return unsent(err) // the browser was never reached, or nobody clicked Allow
		}
	}
	defer conn.Close()
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		// The daemon reads one whole request before it acts.
		return unsent(exit.New(exit.Upstream, "send to daemon: %v", err))
	}
	var resp Response
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		// The daemon had the request, so it may have acted on it.
		e := exit.New(exit.Upstream, "daemon closed the connection: %v (see %s)", err, log)
		e.Retry = retryFor(req.Op, req.Args, nil)
		return e
	}
	if len(resp.Since) > 0 && req.Late != nil {
		req.Late(resp.Since)
	}
	if strings.HasPrefix(resp.Error, "unknown daemon op") {
		// The running daemon is an older bx, kept alive across an upgrade
		// so the browser does not ask to Allow again.
		return unsent(exit.New(exit.User, "the running bx connection is older than this bx and lacks %q: run bx stop (the browser will ask to Allow once more)", req.Op))
	}
	if resp.Error != "" {
		e := &exit.Error{Code: resp.Code, Msg: resp.Error, Retry: resp.Retry}
		if e.Retry == "" { // a daemon from before retry: judge by the op alone
			e.Retry = retryFor(req.Op, req.Args, &exit.Error{Code: resp.Code})
		}
		return e
	}
	if out != nil && len(resp.Data) > 0 {
		return json.Unmarshal(resp.Data, out)
	}
	return nil
}

// Running reports whether a daemon answers on the browser's socket.
func Running(browser string) bool {
	sock, _, _, err := paths(browser)
	if err != nil {
		return false
	}
	conn, err := net.Dial("unix", sock)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// startAndDial starts a daemon under an exclusive lock, so two commands
// that start at once do not start two daemons (and two Allow prompts).
func startAndDial(browser, sock, lock, log string) (net.Conn, error) {
	lf, err := os.OpenFile(lock, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	defer lf.Close()
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
		return nil, err
	}
	defer syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)

	// Another command may have started it while we waited for the lock.
	if conn, err := net.Dial("unix", sock); err == nil {
		return conn, nil
	}
	if err := spawn(browser, log); err != nil {
		return nil, err
	}
	conn, err := net.Dial("unix", sock)
	if err != nil {
		return nil, exit.New(exit.Upstream, "daemon started but its socket does not answer: %v (see %s)", err, log)
	}
	return conn, nil
}

// spawn runs `bx __daemon` detached and waits for its one-line handshake on
// stdout: {} once connected and listening, or an error with a code.
func spawn(browser, log string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	logf, err := os.OpenFile(log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer logf.Close()

	cmd := exec.Command(self, "__daemon", "--browser", browser)
	cmd.Stderr = logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return exit.New(exit.Upstream, "start daemon: %v", err)
	}
	defer cmd.Process.Release()

	line := make(chan string, 1)
	go func() {
		s, _ := bufio.NewReader(stdout).ReadString('\n')
		line <- s
	}()
	select {
	case s := <-line:
		return handshake(s, log)
	case <-time.After(connectWait + 10*time.Second):
		_ = cmd.Process.Kill()
		return exit.New(exit.Permission, "timed out waiting for the browser to allow the connection")
	}
}

func handshake(s, log string) error {
	var r Response
	if err := json.Unmarshal([]byte(s), &r); err != nil {
		return exit.New(exit.Upstream, "daemon failed to start (see %s)", log)
	}
	if r.Error != "" {
		return &exit.Error{Code: r.Code, Msg: r.Error}
	}
	return nil
}

// errorResponse turns err into a Response carrying its exit code.
func errorResponse(err error) Response {
	var e *exit.Error
	if errors.As(err, &e) {
		return Response{Error: e.Msg, Code: e.Code}
	}
	return Response{Error: fmt.Sprint(err), Code: exit.Upstream}
}

// howToWork is mode, pace, typing and tabs for this process's requests:
// the environment's BX_MODE, BX_PACE, BX_TYPING and BX_TABS, else the
// config's. A task's own choices (start, done's keep_tabs) override them in
// the daemon. BX_FOLLOW=1, the
// old way to bring tabs to the front, means watch.
func howToWork() map[string]string {
	c := LoadConfig()
	out := map[string]string{}
	for _, k := range []string{"mode", "pace", "typing", "tabs"} {
		out[k] = c.Choice(k)
		if v := os.Getenv("BX_" + strings.ToUpper(k)); slices.Contains(choices[k], v) {
			out[k] = v
		}
	}
	if os.Getenv("BX_FOLLOW") == "1" && os.Getenv("BX_MODE") == "" {
		out["mode"] = "watch"
	}
	return out
}

// SessionID names the agent session this process's requests belong to.
// The MCP server sets one per connection; the CLI uses $BX_SESSION, else
// the agent app's session, else one shared session per day.
var SessionID string

// Harness names the agent app driving bx, when the MCP client said which
// in its initialize request.
var Harness string

// harnessSession is the agent app running bx and its own session id, from
// the variables Claude Code and Codex set for the tools and MCP servers
// they start. Both are empty outside an agent app.
func harnessSession() (name, id string) {
	name = Harness
	switch {
	case os.Getenv("CLAUDE_CODE_SESSION_ID") != "":
		id = os.Getenv("CLAUDE_CODE_SESSION_ID")
		if name == "" {
			name = "claude-code"
		}
	case os.Getenv("CODEX_THREAD_ID") != "":
		id = os.Getenv("CODEX_THREAD_ID")
		if name == "" {
			name = "codex"
		}
	}
	return name, id
}

// projectDir is the folder the agent works in.
func projectDir() string {
	if d := os.Getenv("CLAUDE_PROJECT_DIR"); d != "" {
		return d
	}
	d, _ := os.Getwd()
	return d
}

// CurrentSession is the session this process's requests belong to.
func CurrentSession() string { return sessionID() }

// NewSessionID names a new bx session. Inside an agent app that says
// which session it is in, the id is derived from that one, so the MCP
// server and every CLI command of one conversation share it; otherwise it
// is random. Either way it starts with bx- and is unique.
func NewSessionID() string {
	if name, id := harnessSession(); id != "" {
		sum := sha256.Sum256([]byte(name + "/" + id))
		return "bx-" + hex.EncodeToString(sum[:6])
	}
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return "bx-" + time.Now().Format("20060102") + "-" + hex.EncodeToString(b)
}

func sessionID() string {
	if SessionID != "" {
		return SessionID
	}
	if id := os.Getenv("BX_SESSION"); id != "" {
		return id
	}
	if _, id := harnessSession(); id != "" {
		return NewSessionID()
	}
	return "cli-" + time.Now().Format("2006-01-02")
}

// checkedVersion records the browsers whose running daemon this process
// has compared with its own version.
var checkedVersion sync.Map

// replaceOlder stops the browser's daemon when it runs an older bx than
// this one, so the next request starts a current one. A daemon outlives
// upgrades (an npx MCP server updates itself on its next launch), and an
// older one lacks the newer ops and behaviour: it would answer start,
// done or batch with errors the agent can't fix. Replacing it costs one
// Allow click in the browser. It checks once per process, and never for a
// development build.
func replaceOlder(browser, sock string) {
	if Version == "dev" {
		return
	}
	if _, done := checkedVersion.LoadOrStore(browser, true); done {
		return
	}
	var st Status
	if ask(sock, Request{Op: "status"}, &st) != nil || !olderVersion(st.Version, Version) {
		return
	}
	_ = ask(sock, Request{Op: "stop"}, nil)
	for i := 0; i < 50; i++ { // wait until it lets go of the socket
		if c, err := net.Dial("unix", sock); err != nil {
			return
		} else {
			c.Close()
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// ask sends one request to the daemon on sock and decodes its data.
func ask(sock string, req Request, out any) error {
	conn, err := net.DialTimeout("unix", sock, 2*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return err
	}
	var resp Response
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		return err
	}
	if out != nil && len(resp.Data) > 0 {
		return json.Unmarshal(resp.Data, out)
	}
	return nil
}

// olderVersion reports whether release a (such as v0.3.0) is older than
// release b. A missing or unparsable version counts as older than any
// release; "dev" is never older.
func olderVersion(a, b string) bool {
	if a == "dev" {
		return false
	}
	pa, okA := semver(a)
	pb, okB := semver(b)
	if !okB {
		return false
	}
	if !okA {
		return true
	}
	for i := range pa {
		if pa[i] != pb[i] {
			return pa[i] < pb[i]
		}
	}
	return false
}

func semver(v string) ([3]int, bool) {
	var p [3]int
	parts := strings.Split(strings.TrimPrefix(v, "v"), ".")
	if len(parts) != 3 {
		return p, false
	}
	for i, s := range parts {
		n, err := strconv.Atoi(strings.SplitN(s, "-", 2)[0])
		if err != nil {
			return p, false
		}
		p[i] = n
	}
	return p, true
}
