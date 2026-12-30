package app

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/Facets-cloud/bx/internal/daemon"
	"github.com/Facets-cloud/bx/internal/exit"
)

// bx mcp is a Model Context Protocol server on stdio for MCP-only clients
// such as Claude Desktop and Cursor. Every tool forwards to the same
// background daemon the CLI uses, so all clients share one browser
// connection and the browser asks to Allow once per launch.

const mcpProtocol = "2025-06-18"

type rpcMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// mcpTool is one tool: its schema, and how to run it.
type mcpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	run         func(args map[string]any) (mcpContent, error)
}

// mcpContent is a tool result: text, or an image for screenshots.
type mcpContent struct {
	text  string
	image []byte
	late  []string // what the page did after the tab's last reply; set on errors too
}

func (c *mcpContent) gotLate(lines []string) { c.late = lines }

func cmdMCP(e env) error {
	return serveMCP(os.Stdin, os.Stdout)
}

func serveMCP(in io.Reader, out io.Writer) error {
	// One MCP connection is one agent: its calls share a session in bx,
	// named after the agent app's own session when it tells us one.
	daemon.SessionID = daemon.NewSessionID()
	tools := mcpTools()
	byName := map[string]mcpTool{}
	for _, t := range tools {
		byName[t.Name] = t
	}
	var mu sync.Mutex
	enc := json.NewEncoder(out)
	send := func(m rpcMsg) {
		m.JSONRPC = "2.0"
		mu.Lock()
		defer mu.Unlock()
		_ = enc.Encode(m)
	}
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	var wg sync.WaitGroup
	for sc.Scan() {
		var m rpcMsg
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			send(rpcMsg{Error: &rpcError{-32700, "parse error"}})
			continue
		}
		if len(m.ID) == 0 {
			continue // a notification, such as notifications/initialized
		}
		// Tool calls can wait on the page for a while; answer each in its
		// own goroutine so pings and other calls are not held up.
		wg.Add(1)
		go func() {
			defer wg.Done()
			send(handleMCP(m, tools, byName))
		}()
	}
	wg.Wait()
	// The client's session is over: tell the browsers it used, so their
	// on-page pointers say Done and go away instead of waiting to time out.
	// No tab closes: the client may only be restarting this server.
	usedBrowsers.Range(func(name, _ any) bool {
		_ = daemon.Call(name.(string), daemon.Request{Op: "done", Args: map[string]string{"keep_tabs": "true"}}, nil, false)
		return true
	})
	return sc.Err()
}

// usedBrowsers holds the names of the browsers this MCP session drove.
var usedBrowsers sync.Map

func handleMCP(m rpcMsg, tools []mcpTool, byName map[string]mcpTool) rpcMsg {
	reply := rpcMsg{ID: m.ID}
	switch m.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
			ClientInfo      struct {
				Name string `json:"name"`
			} `json:"clientInfo"`
		}
		_ = json.Unmarshal(m.Params, &p)
		if p.ClientInfo.Name != "" {
			daemon.Harness = p.ClientInfo.Name // such as claude-code or codex-mcp-client
		}
		v := p.ProtocolVersion
		if v == "" {
			v = mcpProtocol
		}
		reply.Result = map[string]any{
			"protocolVersion": v,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "bx", "version": Version},
			"instructions":    mcpInstructions,
		}
	case "ping":
		reply.Result = map[string]any{}
	case "tools/list":
		reply.Result = map[string]any{"tools": tools}
	case "tools/call":
		reply.Result = callTool(m.Params, byName)
	default:
		reply.Error = &rpcError{-32601, "method not found: " + m.Method}
	}
	return reply
}

const mcpInstructions = `bx drives the user's own running browser, in a named profile, with their logins. ` +
	`If a call fails, run doctor. If remote debugging is off, ask the user to turn it on at the page doctor names ` +
	`(such as brave://inspect/#remote-debugging), or, if they would rather you did it, to quit the browser so you can run setup. ` +
	`Open a URL with open (profile is optional: it defaults to the one the user last used; name one when the task belongs to a ` +
	`particular account, see list_profiles). open returns the page's interactive elements, each with a ref like e12. ` +
	`An element argument takes a ref, a role and name as the page lists them (button "Next", or textbox "Name" #2 for the second, ` +
	`which waits up to 10s to appear), or a CSS selector. Work in few calls: once you understand the page, send the steps as one batch; ` +
	`role and name let one batch go across screens. Every tool also takes browser (default: the user's) and the waiting ones a timeout (default 30s). ` +
	`Each action reports changes; after a big change it returns the new screen, so you rarely need another snapshot. ` +
	`What the page did after a reply comes first in the next action's or snapshot's reply on that tab, under "since the last reply:"; ` +
	`a read, such as eval, only says that the page changed. To see a slow result now, use wait: it returns what changed. ` +
	`Get data out with one eval that returns only the fields you need. Begin a browser task with start (a short title), and when it is finished call done once with a short summary. Ask the user before submitting forms, sending messages, ` +
	`buying or deleting. The first call after the browser starts makes it ask the user to Allow. ` +
	`To debug a page, use console and network (pass since with the last id you saw, to see only what an action caused), ` +
	`then network with request for the failing request's bodies; storage, performance and emulate cover the rest.`

func callTool(params json.RawMessage, byName map[string]mcpTool) map[string]any {
	var p struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return toolError(exit.New(exit.Validation, "bad tools/call params"))
	}
	t, ok := byName[p.Name]
	if !ok {
		return toolError(exit.New(exit.Validation, "unknown tool %q", p.Name))
	}
	if p.Arguments == nil {
		p.Arguments = map[string]any{}
	}
	if err := checkArgs(t, p.Arguments); err != nil {
		return toolError(err)
	}
	return toolResult(t.run(p.Arguments))
}

// toolResult is a tool's reply. Late changes come first, as a text of their
// own, so the result after them still parses as before.
func toolResult(c mcpContent, err error) map[string]any {
	res := map[string]any{}
	var content []any
	if len(c.late) > 0 {
		content = append(content, map[string]any{"type": "text", "text": lateHeader + "\n" + strings.Join(c.late, "\n")})
	}
	switch {
	case err != nil:
		res = toolError(err)
		content = append(content, res["content"].([]any)...)
	case c.image != nil:
		content = append(content, map[string]any{
			"type": "image", "mimeType": "image/png", "data": base64.StdEncoding.EncodeToString(c.image)})
		if c.text != "" {
			content = append(content, map[string]any{"type": "text", "text": c.text})
		}
	default:
		content = append(content, map[string]any{"type": "text", "text": c.text})
	}
	res["content"] = content
	return res
}

// checkArgs rejects arguments the tool does not take, so a misnamed one
// (out for pdf's dir) fails instead of being silently dropped. browser and
// timeout are taken by every tool.
func checkArgs(t mcpTool, args map[string]any) error {
	props, _ := t.InputSchema["properties"].(map[string]any)
	var unknown []string
	for k := range args {
		if _, ok := props[k]; !ok && k != "browser" && k != "timeout" {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	slices.Sort(unknown)
	return exit.New(exit.Validation, "%s does not take %s; it takes %s", t.Name,
		strings.Join(unknown, ", "), strings.Join(slices.Sorted(maps.Keys(props)), ", "))
}

// toolError reports err, and whether the call can be made again as it is
// (see exit.RetryOf), so the agent doesn't click or type twice.
func toolError(err error) map[string]any {
	msg := fmt.Sprintf("%v (exit code %d)", err, exit.CodeOf(err))
	switch exit.RetryOf(err) {
	case exit.RetrySafe:
		msg = fmt.Sprintf("%v (exit code %d; safe to retry)", err, exit.CodeOf(err))
	case exit.RetryCheck:
		msg = fmt.Sprintf("%v (exit code %d; it may have acted on the page before it failed: look at the page before retrying)", err, exit.CodeOf(err))
	}
	return map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": msg}}}
}

// argString reads an argument as text; numbers and booleans are formatted.
func argString(args map[string]any, k string) string {
	switch v := args[k].(type) {
	case string:
		return v
	case bool:
		return strconv.FormatBool(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case nil:
		return ""
	default:
		b, _ := json.Marshal(v)
		return string(b)
	}
}

// opTool builds a tool that forwards to a daemon op. fields maps tool
// argument names to the op's argument names.
func opTool(name, desc, op string, props map[string]any, required []string, fields map[string]string) mcpTool {
	return mcpTool{Name: name, Description: desc, InputSchema: schema(props, required),
		run: func(args map[string]any) (mcpContent, error) {
			req := map[string]string{"timeout": argString(args, "timeout")}
			for from, to := range fields {
				req[to] = argString(args, from)
			}
			if req["timeout"] == "" {
				req["timeout"] = "30s"
			}
			return daemonCall(args, op, req)
		}}
}

func daemonCall(args map[string]any, op string, req map[string]string) (mcpContent, error) {
	b, err := chooseBrowser(argString(args, "browser"))
	if err != nil {
		return mcpContent{}, err
	}
	usedBrowsers.Store(b.Name, true)
	var res json.RawMessage
	var c mcpContent
	if err := daemon.Call(b.Name, daemon.Request{Op: op, Args: req, Late: c.gotLate}, &res, true); err != nil {
		return c, err
	}
	c.text = string(res)
	if len(res) == 0 || c.text == "null" {
		c.text = `{"ok":true}`
	}
	return c, nil
}

// schema builds a JSON Schema object; every tool also takes browser and
// timeout.
func schema(props map[string]any, required []string) map[string]any {
	// browser and timeout are explained once, in the server instructions;
	// repeated in full on every tool they cost about 1,700 tokens a turn.
	all := map[string]any{"browser": str("Default: the user's.")}
	for k, v := range props {
		all[k] = v
	}
	s := map[string]any{"type": "object", "properties": all}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }

func num(desc string) map[string]any { return map[string]any{"type": "number", "description": desc} }
func integer(desc string) map[string]any {
	return map[string]any{"type": "integer", "minimum": 0, "description": desc}
}
func boolean(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}

const elDesc = "Ref (e12), role and name (button \"Next\"), or CSS selector."

var (
	tabArg = str("Tab ID from list_tabs or open.")
	elArg  = str(elDesc)
	// waitArg is the timeout, on the tools that wait on a page.
	waitArg = str("How long to wait, such as 10s. Default 30s.")
)

func mcpTools() []mcpTool {
	return append(append(setupTools(), readTools()...), actTools()...)
}

// readTools look at the browser and change nothing.
func readTools() []mcpTool {
	tab, el := tabArg, elArg
	return []mcpTool{
		{Name: "list_profiles", Description: "List the browser's profiles (display name and folder).",
			InputSchema: schema(nil, nil), run: listProfilesTool},
		{Name: "history", Description: "What bx did, from its local log. Without session: recent sessions. With session " +
			"(current, previous or an id): that session as tasks, pages and actions with results. Typed values are not logged.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{
				"session": str("current, previous, or a session id. Omit to list sessions."),
				"limit":   map[string]any{"type": "integer", "description": "At most this many sessions, or a session's last this many tasks."}}},
			run: func(args map[string]any) (mcpContent, error) {
				limit, _ := strconv.Atoi(argString(args, "limit"))
				if limit == 0 {
					limit = 20
				}
				text, err := historyText(argString(args, "session"), limit)
				return mcpContent{text: text}, err
			}},
		{Name: "settings", Description: "Read bx's settings, or change one with key and value. mode, pace, typing and tabs are the defaults " +
			"for every task (change them only when the user asks for a new default; for one task, use start or done's keep_tabs). " +
			"The log settings are log.values, log.days, log.max and log.archive_max. " +
			"You may only raise retention (more days, bigger limits). Lowering logging, or changing log.values, is for the user: " +
			"the error gives the command for them to run.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{
				"key":   str("The setting to change, such as log.days. Omit to read them all."),
				"value": str("The new value, such as 365, 0 (keep forever) or 10GB.")}},
			run: func(args map[string]any) (mcpContent, error) {
				if key := argString(args, "key"); key != "" {
					if err := setSetting(key, argString(args, "value"), true); err != nil {
						return mcpContent{}, err
					}
				}
				return mcpContent{text: daemon.FormatSettings(daemon.LoadConfig().Settings())}, nil
			}},
		{Name: "pins", Description: "Tasks saved to do again. list (default); show: a pin's steps page by page, to follow with values " +
			"you ask the user for (none were logged); pin: save a session's task (default its last titled one) under a name; unpin.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{
				"action":  map[string]any{"type": "string", "enum": []string{"list", "show", "pin", "unpin"}},
				"name":    str("The pin's name, such as Onboard vendor."),
				"session": str("For pin: current, previous or a session id."),
				"task":    map[string]any{"type": "integer", "description": "For pin: the task's number in history's tree."}}},
			run: func(args map[string]any) (mcpContent, error) { return pinsTool(args) }},
		opTool("list_tabs", "List open tabs, optionally only those of one profile.", "tabs",
			map[string]any{"profile": str("Profile name or folder, exact.")}, nil, map[string]string{"profile": "profile"}),
		opTool("open", "Open a URL in a new tab; returns the tab and the page's interactive elements. "+
			"done closes the tabs a task opened unless you keep them.", "open",
			map[string]any{"url": str("http(s), file or about URL."), "profile": str("Profile name or folder. Default: the one last used."), "timeout": waitArg,
				"keep": boolean("Leave this tab open when the task ends, such as a page the user should look at.")},
			[]string{"url"}, map[string]string{"url": "url", "profile": "profile", "keep": "keep"}),
		{Name: "snapshot", Description: "The tab's elements as an indented accessibility tree; each gets a ref like e12 for the actions. " +
			"Prefer this to a screenshot. On a big page, pass interactive for only what can be clicked or typed in (plus headings), " +
			"or within a ref for one part of the page.",
			InputSchema: schema(map[string]any{"tab": tab,
				"interactive": boolean("Only links, buttons, fields and other controls, plus headings. Often 3-6x smaller."),
				"within":      str("A ref: only that element and what is inside it.")}, []string{"tab"}),
			run: snapshotTool},
		opTool("read", "Text or HTML of the page or one element.", "read",
			map[string]any{"tab": tab, "selector": str(elDesc + " Default: body."), "format": str("text (default) or html.")},
			[]string{"tab"}, map[string]string{"tab": "tab", "selector": "selector", "format": "format"}),
		{Name: "screenshot", Description: "PNG of the visible page, the full page, or one element. " +
			"With path, also saves it there and returns the path and size.",
			InputSchema: schema(map[string]any{"tab": tab, "selector": el, "full": boolean("Capture the whole page."),
				"path": str("Absolute file path to save the PNG to; missing folders are created. An existing file is replaced.")}, []string{"tab"}),
			run: screenshotTool},
		opTool("eval", "Run JavaScript in the page and return its JSON result. Takes an expression or a function such as () => document.title.", "eval",
			map[string]any{"tab": tab, "script": str("JavaScript expression or function."),
				"frame": str("Ref of an Iframe line in the snapshot: run the script in the page that frame shows. Default: the tab's own page.")},
			[]string{"tab", "script"},
			map[string]string{"tab": "tab", "script": "script", "frame": "frame"}),
		opTool("wait", "Wait until text appears, or an element is visible (or, with gone, is not). Returns what changed on the page since the tab's last reply, once the tab has a snapshot.", "wait",
			map[string]any{"tab": tab, "text": str("Text to wait for."), "selector": el, "gone": boolean("Wait for it to disappear."), "timeout": waitArg},
			[]string{"tab"}, map[string]string{"tab": "tab", "text": "text", "selector": "selector", "gone": "gone"}),
		opTool("console", "The tab's console messages, uncaught exceptions and failed loads, with where they came from. "+
			"Recorded from the first time bx touched the tab (earlier console messages are included). "+
			"To catch only what an action causes, note the last id first and pass it as since.", "console",
			logProps(tab), []string{"tab"}, logFields),
		opTool("network", "The tab's network requests: method, URL, status, type, time. Pass request (an id such as n12) "+
			"for that request's headers, request body and response body. Requests made before bx touched the tab "+
			"aren't recorded: goto reload to capture a page load.", "network",
			withProp(logProps(tab), "request", str("A request id such as n12: return its headers and bodies.")), []string{"tab"},
			withField(logFields, "request")),
		opTool("storage", "The cookies, localStorage and sessionStorage the tab's page sees (long values cut).", "storage",
			map[string]any{"tab": tab}, []string{"tab"}, map[string]string{"tab": "tab"}),
		opTool("performance", "How the page performs: Core Web Vitals (LCP, CLS, FCP, TTFB) with ratings, load times, "+
			"long animation frames and the scripts behind them, slowest resources, and runtime counters (heap, DOM nodes). "+
			"reload measures a fresh load.", "performance",
			map[string]any{"tab": tab, "reload": boolean("Reload first so the numbers cover a fresh load.")}, []string{"tab"},
			map[string]string{"tab": "tab", "reload": "reload"}),
	}
}

func logProps(tab map[string]any) map[string]any {
	return map[string]any{"tab": tab,
		"errors": boolean("Only errors and warnings (console) or failed and 4xx/5xx requests (network)."),
		"since":  integer("Only entries with an id after this one."),
		"limit":  integer("At most this many of the newest entries. Default 50.")}
}

var logFields = map[string]string{"tab": "tab", "errors": "errors", "since": "since", "limit": "limit"}

func withProp(m map[string]any, k string, v any) map[string]any { m[k] = v; return m }

func withField(m map[string]string, k string) map[string]string {
	c := maps.Clone(m)
	c[k] = k
	return c
}

// setupTools let an MCP-only user check and prepare the browser without
// the CLI. Each runs the CLI command of the same name.
func setupTools() []mcpTool {
	return []mcpTool{
		cliTool("doctor", "Check the browser: installed, profiles readable, remote debugging on (and the page to turn it on), connection, bx version. Run this first when something fails.",
			cmdDoctor, nil),
		cliTool("list_browsers", "Each supported browser: installed, running, remote debugging on, connected, and which is the default.",
			cmdListBrowsers, nil),
		cliTool("setup", "Turn the browser's remote-debugging switch on (or off with off=true). The user must quit the browser first; bx then starts it. Ask the user before running it.",
			cmdSetup, map[string]any{"off": boolean("Turn it off instead.")}),
		cliTool("launch", "Start a separate agent browser with its own profile folder: no setup and no Allow prompt, but its own logins. Then pass browser=<name>-agent. Ask the user first.",
			cmdLaunch, nil),
	}
}

// cliTool runs a CLI command with JSON output and returns that output.
func cliTool(name, desc string, command func(env) error, props map[string]any) mcpTool {
	return mcpTool{Name: name, Description: desc, InputSchema: schema(props, nil),
		run: func(args map[string]any) (mcpContent, error) {
			b, err := chooseBrowser(argString(args, "browser"))
			if err != nil {
				return mcpContent{}, err
			}
			var buf strings.Builder
			a := args2(args)
			e := env{a: a, o: out{json: true, w: &buf, errw: io.Discard}, b: b, mcp: true}
			runErr := command(e)
			// doctor reports failed checks as an error, but its output is the
			// answer the client needs.
			if buf.Len() > 0 {
				return mcpContent{text: buf.String()}, nil
			}
			if runErr != nil {
				return mcpContent{}, runErr
			}
			return mcpContent{text: `{"ok":true}`}, nil
		}}
}

// args2 turns tool arguments into CLI flags (booleans set when true).
func args2(in map[string]any) args {
	a := args{flags: map[string]string{}}
	for k, v := range in {
		if b, ok := v.(bool); ok {
			if b {
				a.flags[k] = "true"
			}
			continue
		}
		a.flags[k] = argString(in, k)
	}
	return a
}

// actTools change the page or the browser.
func actTools() []mcpTool {
	tab, el := tabArg, elArg
	return []mcpTool{
		opTool("goto", "Navigate the tab to a URL, or back, forward or reload.", "goto",
			map[string]any{"tab": tab, "url": str("A URL, or back, forward or reload."), "timeout": waitArg}, []string{"tab", "url"},
			map[string]string{"tab": "tab", "url": "url"}),
		opTool("click", "Click an element. Reports navigation, new tabs and dialogs.", "click",
			map[string]any{"tab": tab, "element": el, "double": boolean("Double-click.")}, []string{"tab", "element"},
			map[string]string{"tab": "tab", "element": "selector", "double": "double"}),
		opTool("hover", "Move the mouse over an element.", "hover",
			map[string]any{"tab": tab, "element": el}, []string{"tab", "element"}, map[string]string{"tab": "tab", "element": "selector"}),
		opTool("drag", "Drag one element onto another.", "drag",
			map[string]any{"tab": tab, "from": el, "to": el}, []string{"tab", "from", "to"},
			map[string]string{"tab": "tab", "from": "from", "to": "to"}),
		{Name: "fill", Description: "Set form fields: text is typed in, a select takes an option's value or text, a checkbox or radio takes true or false.",
			InputSchema: schema(map[string]any{"tab": tab, "fields": map[string]any{
				"type": "array", "description": "Fields to set, in order.",
				"items": map[string]any{"type": "object", "required": []string{"element", "value"},
					"properties": map[string]any{"element": el, "value": str("The value.")}}}}, []string{"tab", "fields"}),
			run: fillTool},
		{Name: "batch", Description: "Run several actions on one tab in one call, in order; each waits for the page to settle. " +
			"Stops at the first failure or dialog and says how many ran. Refs go stale after a step navigates.",
			InputSchema: schema(map[string]any{"tab": tab, "timeout": waitArg, "steps": map[string]any{
				"type": "array", "description": "Steps in order.",
				"items": map[string]any{"type": "object", "required": []string{"action"},
					"properties": map[string]any{
						"action":  map[string]any{"type": "string", "enum": []string{"click", "hover", "fill", "type", "key", "goto", "wait", "upload", "scroll"}},
						"element": str("For click, hover, fill, wait, upload, scroll and type."),
						"value":   str("For fill."),
						"text":    str("For type, or the text wait waits for."),
						"submit":  str("For type: a key to press after, such as Enter."),
						"key":     str("For key: Enter, Tab, Meta+a."),
						"url":     str("For goto: a URL, back, forward or reload."),
						"double":  boolean("For click: double-click."),
						"gone":    boolean("For wait: wait for it to disappear."),
						"files": map[string]any{"type": "array", "items": map[string]any{"type": "string"},
							"description": "For upload: absolute file paths for the file input element."}}}}}, []string{"tab", "steps"}),
			run: batchTool},
		opTool("type", "Type text into an element (clicked first) or what has focus, then optionally press a key. "+
			"For editors, autocompletes and grids; fill is for plain fields. A page that ignores pasted text gets it key by key.", "type",
			map[string]any{"tab": tab, "element": str("Default: what has focus."), "text": str("Text to type."), "submit": str("Key to press after, such as Enter.")},
			[]string{"tab", "text"}, map[string]string{"tab": "tab", "element": "selector", "text": "text", "submit": "submit"}),
		opTool("key", "Press a key or combination: Enter, Escape, Tab, ArrowDown, Meta+a.", "key",
			map[string]any{"tab": tab, "key": str("Key or combination.")}, []string{"tab", "key"},
			map[string]string{"tab": "tab", "key": "keys"}),
		{Name: "upload", Description: "Set the files of a file input.",
			InputSchema: schema(map[string]any{"tab": tab, "element": el, "files": map[string]any{
				"type": "array", "items": map[string]any{"type": "string"}, "description": "Absolute file paths."}},
				[]string{"tab", "element", "files"}),
			run: uploadTool},
		opTool("download", "Click a link or button that downloads a file, and wait until it is saved. "+
			"Returns the file's path and size. Use it, not click, for downloads: clicked downloads can be dropped.", "download",
			map[string]any{"tab": tab, "element": el, "dir": str("Folder to save in. Default: ~/Downloads."),
				"name": str("File name to save as. Default: the name the site gives. An existing file is never replaced.")},
			[]string{"tab", "element"}, map[string]string{"tab": "tab", "element": "selector", "dir": "dir", "name": "name"}),
		opTool("pdf", "Save the page as a PDF, for pages with no download of their own, such as an order or receipt page. "+
			"Returns the file's path and size.", "pdf",
			map[string]any{"tab": tab, "dir": str("Folder to save in. Default: ~/Downloads."),
				"name": str("File name. Default: the page's title. An existing file is never replaced.")},
			[]string{"tab"}, map[string]string{"tab": "tab", "dir": "dir", "name": "name"}),
		opTool("mouse", "Click, double-click, right-click, move or scroll at a point, for what has no element to name: "+
			"a canvas, a map, a chart, a spreadsheet grid. x and y are pixels of a screenshot of the tab.", "mouse",
			map[string]any{"tab": tab, "action": map[string]any{"type": "string", "enum": []string{"click", "double", "right", "move", "wheel"}},
				"x": num("Pixels from the left of a screenshot."), "y": num("Pixels from the top of a screenshot."),
				"dx": num("For wheel: pixels to scroll right."), "dy": num("For wheel: pixels to scroll down.")},
			[]string{"tab", "action", "x", "y"},
			map[string]string{"tab": "tab", "action": "action", "x": "x", "y": "y", "dx": "dx", "dy": "dy"}),
		opTool("change_storage", "Set, delete or clear a cookie, localStorage or sessionStorage item of the tab's site. "+
			"These are the user's logins: bx shows them a dialog for each change and goes on only if they Allow it. "+
			"Tell the user what you will change and why before you call it.", "storage-change",
			map[string]any{"tab": tab, "action": map[string]any{"type": "string", "enum": []string{"set", "delete", "clear"}},
				"area": map[string]any{"type": "string", "enum": []string{"cookies", "local", "session"}},
				"name": str("Cookie or item name. Not for clear."), "value": str("For set.")},
			[]string{"tab", "action", "area"},
			map[string]string{"tab": "tab", "action": "action", "area": "area", "name": "name", "value": "value"}),
		opTool("mock", "Answer the tab's requests to matching URLs with a made-up response, to see how the page handles an error "+
			"or other data. Lasts until removed, the tab closes or bx stops. Returns the tab's mocks.", "mock",
			map[string]any{"tab": tab, "url": str("URL pattern: * matches any run of characters, such as */api/orders*. With remove and no url: all."),
				"status": num("HTTP status. Default 200."), "body": str("Response body."),
				"content_type": str("Default: application/json."), "remove": boolean("Remove the mock for url instead.")},
			[]string{"tab"},
			map[string]string{"tab": "tab", "url": "url", "status": "status", "body": "body", "content_type": "content_type", "remove": "remove"}),
		opTool("dialog", "Accept or dismiss the alert, confirm or prompt open on the tab.", "dialog",
			map[string]any{"tab": tab, "action": map[string]any{"type": "string", "enum": []string{"accept", "dismiss"}},
				"text": str("Reply for a prompt.")}, []string{"tab", "action"},
			map[string]string{"tab": "tab", "action": "action", "text": "text"}),
		opTool("start", "Call first in a browser task; the page's pointer shows the title between your calls. "+
			"mode watch brings the tab you work in to the front, when the user wants to see it (\"show me\", \"let me watch\"); "+
			"fast leaves the browser where it is. pace human slows each step down, only when the user asks for it. "+
			"Leave out what the user didn't ask for: their settings apply. Call again with the same title to change them; "+
			"a new title before done makes done keep all the task's tabs, since bx can't tell it from another subagent's task.", "start",
			map[string]any{"title": str("The task, in a few words."),
				"mode":   map[string]any{"type": "string", "enum": []string{"fast", "watch"}},
				"pace":   map[string]any{"type": "string", "enum": []string{"full", "human"}},
				"typing": map[string]any{"type": "string", "enum": []string{"paste", "keys"}}},
			[]string{"title"}, map[string]string{"title": "title", "mode": "task_mode", "pace": "task_pace", "typing": "task_typing"}),
		opTool("done", "Call this once when you have finished the user's browser task, with a one-line summary such as "+
			"\"Filled the access form, not submitted\". The pointer on the page shows Done and your summary, then goes away. "+
			"It closes the tabs the task opened, except those opened with keep (tabs that were open before are never closed); "+
			"in watch mode, or after start with a new title, it keeps them all. It returns the ones it closed and, in opened_tabs, "+
			"the ones that stay open: close the ones the user doesn't need with close_tab. Don't call it between steps.", "done",
			map[string]any{"summary": str("What you did, in under 60 characters."),
				"keep_tabs": boolean("Leave every tab the task opened open, such as when the user wants to see the results.")},
			nil, map[string]string{"summary": "summary", "keep_tabs": "keep_tabs"}),
		opTool("close_tab", "Close a tab. Close only tabs you opened.", "close",
			map[string]any{"tab": tab}, []string{"tab"}, map[string]string{"tab": "tab"}),
		opTool("emulate", "Change how the tab looks to the page, for testing: viewport (390x844, 390x844@3,mobile), "+
			"network (offline, slow-3g, fast-3g), cpu (slowdown factor such as 4), geo (lat,lon), color (dark, light). "+
			"Each also takes off; reset turns all off. Settings last until bx stop.", "emulate",
			map[string]any{"tab": tab, "viewport": str("WIDTHxHEIGHT[@SCALE][,mobile], or off."),
				"network": str("offline, slow-3g, fast-3g or off."), "cpu": str("CPU slowdown factor 1-20, or off."),
				"geo": str("LATITUDE,LONGITUDE, or off. The page still needs the user's location permission."), "color": str("dark, light or off."),
				"reset": boolean("Turn every emulation off.")}, []string{"tab"},
			map[string]string{"tab": "tab", "viewport": "viewport", "network": "network", "cpu": "cpu", "geo": "geo", "color": "color", "reset": "reset"}),
		opTool("cdp", "Send any Chrome DevTools Protocol command, for what the other tools don't cover. "+
			"With tab, it goes to that tab; without, to the browser. Returns the raw result.", "cdp",
			map[string]any{"method": str("Such as Page.getLayoutMetrics or Storage.getUsageAndQuota."),
				"params": map[string]any{"type": "object", "description": "The command's parameters."}, "tab": tab},
			[]string{"method"}, map[string]string{"method": "method", "params": "params", "tab": "tab"}),
	}
}

func listProfilesTool(args map[string]any) (mcpContent, error) {
	b, err := chooseBrowser(argString(args, "browser"))
	if err != nil {
		return mcpContent{}, err
	}
	ps, err := b.Profiles()
	if err != nil {
		return mcpContent{}, err
	}
	out, _ := json.Marshal(map[string]any{"browser": b.Name, "profiles": ps})
	return mcpContent{text: string(out)}, nil
}

func screenshotTool(args map[string]any) (mcpContent, error) {
	b, err := chooseBrowser(argString(args, "browser"))
	if err != nil {
		return mcpContent{}, err
	}
	req := map[string]string{"tab": argString(args, "tab"), "selector": argString(args, "selector"),
		"full": argString(args, "full"), "timeout": argString(args, "timeout")}
	if req["timeout"] == "" {
		req["timeout"] = "30s"
	}
	path := argString(args, "path")
	if path != "" && !filepath.IsAbs(path) {
		return mcpContent{}, exit.New(exit.Validation, "screenshot: path must be absolute, got %q", path)
	}
	var img daemon.Image
	var c mcpContent
	if err := daemon.Call(b.Name, daemon.Request{Op: "screenshot", Args: req, Late: c.gotLate}, &img, true); err != nil {
		return c, err
	}
	c.image = img.PNG
	if path == "" {
		return c, nil
	}
	if err := savePNG(path, img.PNG); err != nil {
		return c, err
	}
	out, _ := json.Marshal(map[string]any{"path": path, "bytes": len(img.PNG)})
	c.text = string(out)
	return c, nil
}

// savePNG writes a screenshot to path, creating missing folders.
func savePNG(path string, png []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return exit.New(exit.User, "screenshot: %v", err)
	}
	if err := os.WriteFile(path, png, 0o644); err != nil {
		return exit.New(exit.User, "screenshot: %v", err)
	}
	return nil
}

func fillTool(args map[string]any) (mcpContent, error) {
	raw, _ := json.Marshal(args["fields"])
	var fields []struct {
		Element string `json:"element"`
		Value   any    `json:"value"`
	}
	if err := json.Unmarshal(raw, &fields); err != nil || len(fields) == 0 {
		return mcpContent{}, exit.New(exit.Validation, "fields must be a list of {element, value}")
	}
	pairs := make([][2]string, len(fields))
	for i, f := range fields {
		pairs[i] = [2]string{f.Element, argString(map[string]any{"v": f.Value}, "v")}
	}
	b, _ := json.Marshal(pairs)
	req := map[string]string{"tab": argString(args, "tab"), "pairs": string(b), "timeout": argString(args, "timeout")}
	if req["timeout"] == "" {
		req["timeout"] = "30s"
	}
	return daemonCall(args, "fill", req)
}

func uploadTool(args map[string]any) (mcpContent, error) {
	raw, _ := json.Marshal(args["files"])
	req := map[string]string{"tab": argString(args, "tab"), "selector": argString(args, "element"),
		"files": string(raw), "timeout": argString(args, "timeout")}
	if req["timeout"] == "" {
		req["timeout"] = "30s"
	}
	return daemonCall(args, "upload", req)
}

// snapshotTool returns the snapshot as indented text, about half the
// tokens of the same snapshot as JSON.
func snapshotTool(args map[string]any) (mcpContent, error) {
	c, err := daemonCall(args, "snapshot", map[string]string{"tab": argString(args, "tab"), "timeout": orDefault(argString(args, "timeout"), "30s")})
	if err != nil {
		return c, err
	}
	var s daemon.Snapshot
	if err := json.Unmarshal([]byte(c.text), &s); err != nil {
		return c, err
	}
	interactive, _ := args["interactive"].(bool)
	if s, err = s.Filter(argString(args, "within"), interactive); err != nil {
		return c, err
	}
	c.text = s.Text()
	return c, nil
}

func orDefault(v, d string) string {
	if v == "" {
		return d
	}
	return v
}

func batchTool(args map[string]any) (mcpContent, error) {
	steps, err := json.Marshal(args["steps"])
	if err != nil {
		return mcpContent{}, err
	}
	return daemonCall(args, "batch", map[string]string{"tab": argString(args, "tab"), "steps": string(steps),
		"timeout": orDefault(argString(args, "timeout"), "30s")})
}
