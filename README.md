# bx · browser exec

[![scuffmark](https://scuffmark.facets.cloud/badge/bx.svg)](https://scuffmark.facets.cloud/c/bx)

Like `docker exec`, but the container is your browser. bx lets coding
agents (Claude Code, Codex, Cursor, Claude Desktop) run their steps inside
the Chromium browser you already have open, in the profile you name, with
your logins. No separate test browser and no copied cookies. It can click
through a page and read its console, network and storage, like you would
in DevTools.

See it run: **https://facets-cloud.github.io/bx/** has the demo video and
six real agent runs.

bx is one Go binary with no runtime dependencies. It is a CLI and an MCP
server (JSON-RPC 2.0 on stdio), talks to the browser over the DevTools
Protocol, and has no telemetry.

**Platforms:** macOS, on Apple silicon and Intel. bx's lookup of browsers,
profiles and processes is Mac-specific; the browsers offer the same remote
debugging on every OS, so Linux and Windows ports are welcome.

```
> Place order does nothing on staging. Reproduce it and find the root cause.

start     "Debug Place order on staging"
open      127.0.0.1:8765  profile=Personal    "Checkout · Acme Store"
snapshot  e25 button "Place order"
click     e25                                  navigated: false
console   TypeError: Cannot read properties of undefined (reading 'toFixed')
network   POST /api/checkout 500
network   request=n2                           {"error": "coupon SAVE10 expired"}
done      "Reproduced Place order failure; found root cause"
```

## Before you start

- **A browser built on Chromium 144 or later.** That's Chrome 144+, or
  Brave, Edge, Arc or Vivaldi on Chromium 144+. Brave is the one tested end
  to end. The browser's About page shows its Chromium version.
- **Remote debugging on**, once per browser, at its inspect page:
  `brave://inspect/#remote-debugging` (Chrome and Arc: `chrome://`, Edge:
  `edge://`, Vivaldi: `vivaldi://`). Chromium 144 added this switch. Or quit
  the browser and let the agent run `setup`, which turns it on for you.
- **Full Disk Access on macOS 27 and later**, for the app that runs bx:
  your terminal, editor, Claude Desktop, Cursor or other agent app. bx reads
  the browser's `DevToolsActivePort` and `Local State` files, and macOS
  blocks that without it. [Why](#turn-on-remote-debugging).
- **One Allow click** per browser run, when bx first connects.

The `launch` tool skips the last two: it starts a separate copy of the
browser, with its own logins, that needs neither.

## How it works

The agent snapshots a page and gets one line per thing it can click or type
in, each with a ref:

```
e4 textbox "Email" = "ana@example.com"
e12 button "Next"
e27 combobox "Country" value="India"
```

It acts by ref (`click e12`), by role and name (`button "Next"`, or
`textbox "Email" #2` for the second), or by CSS selector. A role and name
waits up to 10 s for the element to appear, so a `batch` can plan screens it
hasn't seen yet. bx answers an action as soon as its effect shows on the
page, or once a navigation it started has loaded, and returns only what
changed: `+` added, `-` removed, `~` changed. When nothing shows, it waits at
least 200 ms and for the page to go quiet. After a new page it returns the
new screen instead. A command sent right after a fast answer first waits out
those 200 ms and the quiet (3 s at most), so it doesn't act on a "Loading...".
What the page does later comes first in the reply to the
next action or snapshot on the tab, under `since the last reply:`
(`since_last_reply` in JSON); a read, such as `eval`, only says that the page
changed. `bx wait` returns what changed while it waited. Refs stay the same
while an element stays on the page, so the agent rarely needs a second
snapshot.

Measured:

- `snapshot --interactive` of a Wikipedia article: 29 KB instead of 155 KB
  for the full tree. `--within e12` shows one part of the page.
- A six-step signup wizard ran as one 32-step `batch`: 8 s at full pace.
- The MCP server uses about 29 MB of memory (about 95 MB started through
  npx).

### One Allow per browser run

The browser asks you to Allow each new DevTools connection. So the first bx
command starts a background process that holds one connection, and every
later command, from any terminal or agent session, goes through it over a
Unix socket in `~/Library/Application Support/bx/`. You click Allow once per
browser run, and once more after an upgrade replaces the background process.
It exits when the browser quits or on `bx stop`, never just for being idle.

The process stays attached to every tab it touches. That keeps the tab's
focus emulated, so a background tab takes typing like the front one; it
lets an action that opens an alert or confirm stop and report it (`dialog`
answers it); and it keeps refs valid until the tab navigates.

The DevTools Protocol opens tabs only in the profile the browser treats as
current. For any other profile bx asks the browser to open the page with
`--profile-directory` and finds the new tab. To learn which tabs belong to
which profile, it opens a `data:` page carrying a random nonce in that
profile once, reads which context it landed in, and closes it.

## Modes

You choose per task, in plain words. The agent passes your choice to bx's
`start` tool, and can call `start` again to change it halfway through.
There are two separate choices: where the browser is (mode) and how fast
bx goes (pace).

| You say | Mode | Pace | What happens |
| --- | --- | --- | --- |
| nothing, or "in the background" | `fast` (default) | `full` (default) | The browser stays where it is, so you keep working. New tabs open behind the one you're on. Each step runs as soon as the page settles. |
| "show me", "let me watch" | `watch` | `full` | The tab bx works in comes to the front, and follows bx from tab to tab and profile to profile. |
| "at human pace", "slowly" | (unchanged) | `human` | The pointer glides with the real mouse, clicks land near the middle rather than on it, a native dropdown unfolds to the choice, and batch steps pause briefly. |

A 32-step form took 8 s at full pace and 50 s at human pace. Every mode
scrolls what it acts on into view and sends real mouse and keyboard
events, the kind a page can't tell from yours.

Two cases still bring a tab forward in `fast` mode, because bx has to ask
the browser's app to open a page, and the browser shows it: opening a tab
in a profile other than the one the browser treats as current (the
DevTools Protocol can't open tabs there), and the first `open` in each
profile per browser run, when bx opens a probe page to learn which tabs
belong to that profile.

`typing` is `paste` (default: the text goes in at once, as a paste, which
plain fields, rich text editors and autocompletes accept) or `keys` (typed
key by key, for sites that react only to key presses). If a page ignores
pasted text, bx types key by key on its own.

### The pointer

While a task runs, a pointer with a "bx" tag shows where bx is acting. The
tag says what it is doing (`Click "Next"`, `Paste 74 characters`,
`Read the page`) and, in a batch, which step it is on (`7/32`). A click
shows a ripple. Between calls it shows `Working on: <title>`. After `done`
it shows "Done" and the summary, then goes away. If an agent never calls
`done`, the pointer goes away 20 seconds after its last command (2 minutes
for a titled task), or when its MCP connection ends.

A tab an agent session acts on also carries a takeover mark, from the
session's first command until `done` or until its MCP connection ends. A
blue glow pulses around the page, the tab's title starts with `🔵 bx · `
and its favicon becomes a blue "bx" tag, so the tab strip shows which tabs
bx controls. All three stay when the tab loads another page, and the page
gets its own favicon back at the end. bx hides the glow in its screenshots
and PDFs and reports titles without the prefix.

## Install

There are two ways in. Coding agents have a shell, so they run the `bx`
command. Claude Desktop's chat has no shell, so it runs bx as an MCP server.
[docs/PLUGIN-CLI.md](docs/PLUGIN-CLI.md) says why.

### Coding agents

**Claude Code, the `bx-cli` plugin.** It brings the `bx` command and the
skill, which teaches the agent the workflow and the safety rules. It has no
MCP server and needs no Node. The first time a session starts, it downloads
bx into `~/.local/bin` and checks it against the release's checksums.

```sh
claude plugin marketplace add Facets-cloud/bx && claude plugin install bx-cli@bx
```

Claude Code asks before each `bx` command. To stop the prompts, allow
`Bash(bx:*)`, or only the read commands, such as `Bash(bx snapshot:*)`.

**Claude Code or Codex, the `bx` plugin** (the MCP server plus the same
skill, through `npx`, so it needs Node 18 or later). If you already use it,
nothing changes. Don't install both plugins, or the agent sees bx twice.

```sh
claude plugin marketplace add Facets-cloud/bx && claude plugin install bx@bx
codex plugin marketplace add Facets-cloud/bx && codex plugin add bx@bx
```

**Server only** (Node 18 or later):

```sh
claude mcp add -s user bx -- npx -y @facets-cloud/bx mcp
codex mcp add bx -- npx -y @facets-cloud/bx mcp
```

**Cursor:** run `npx -y @facets-cloud/bx mcp install`, which also adds bx to
Claude Desktop if it's there.

**Any other agent with a shell:**

```sh
curl -fsSL https://facets-cloud.github.io/bx/install.sh | sh
bx skill install
```

`BX_VERSION=v0.8.1` pins a release and `BX_INSTALL_DIR` picks the folder.

### Claude Desktop

Download [bx.mcpb](https://github.com/Facets-cloud/bx/releases/latest/download/bx.mcpb)
and double-click it, then click Install. The bundle carries bx for Apple
silicon and Intel, so there's no Node or terminal to set up. On macOS 27 and
later, give bx itself Full Disk Access, not Claude: Claude Desktop runs an
extension's server as its own app, so Claude's access doesn't reach it. When
bx is blocked, its error names the file to add (it's
`~/Library/Application Support/Claude/Claude Extensions/local.mcpb.facets.bx/server/bx`).
In Full Disk Access, click +, press Cmd+Shift+G, paste that path, turn bx
on, then quit Claude with Cmd+Q and reopen it. To update, install
the new `bx.mcpb`; bx doesn't replace itself inside the extension.

Other MCP apps, such as LM Studio, take this in their MCP config:

```json
{ "mcpServers": { "bx": { "command": "npx", "args": ["-y", "@facets-cloud/bx", "mcp"] } } }
```

Restart the app after adding bx, then ask it to run bx's `doctor` tool. If
you move from `claude mcp add` to a plugin, remove the old copy
(`claude mcp remove -s user bx`) so the agent doesn't see two.

Always use the scoped name `@facets-cloud/bx`: the unscoped npm package `bx`
is an unrelated WebdriverIO tool.

### Turn on remote debugging

Once per browser, turn on its remote-debugging switch (Chromium 144 and
later have it). `doctor` names the page (such as
`brave://inspect/#remote-debugging`), or quit the browser and let the
agent run the `setup` tool, which turns it on and starts the browser
again. The first bx call after that makes the browser ask you to Allow.

On macOS 27 and later, give the app that runs bx (your terminal, editor or
agent app) **Full Disk Access** in System Settings > Privacy & Security.
macOS blocks other apps from browser data folders, where the browser writes
its debugging port and profile names. Without it, bx exits with code 4.

### The binary and the CLI

In any Claude Code or Codex session, paste this:

> Install bx from https://github.com/Facets-cloud/bx

Your agent follows the steps below, installs the bx skill for every agent
it finds, and tells you the two things only you can do.

1. Download the latest release for this Mac (`uname -m` gives `arm64` or
   `x86_64`; the asset is `bx_darwin_arm64.tar.gz` or
   `bx_darwin_amd64.tar.gz`), and check it against the release's
   `checksums.txt` with `shasum -a 256 -c --ignore-missing checksums.txt`.
   Both files are at
   `https://github.com/Facets-cloud/bx/releases/latest/download/<file>`.
2. Unpack it and put `bx` on the PATH, in `~/.local/bin` if that is on the
   PATH, else `/usr/local/bin`. Remove macOS's quarantine flag:
   `xattr -d com.apple.quarantine <path>/bx 2>/dev/null || true`.
3. Run `bx skill install`. It installs the skill for Claude Code and Codex.
   If the user asked for bx as an MCP server, run `bx mcp install` instead
   (or as well), and tell them to restart Claude Desktop or Cursor.
4. On macOS 27 and later, ask the user to give the terminal app **Full
   Disk Access** (see above).
5. Run `bx setup`. It turns on the browser's remote-debugging switch; the
   browser must be quit first, and bx starts it again.
6. Run `bx doctor -o json` and tell the user what still fails, and that the
   first bx command makes the browser ask to Allow, once per browser run.

The CLI does everything the MCP tools do:

```sh
bx list profiles
id=$(bx open https://example.com --profile Work -o json | jq -r .id)
bx snapshot "$id" --interactive        # e12 button "Save"
bx fill "$id" e4 'hello' e7 Green e9 true
printf '%s' "$PW" | bx fill "$id" e5 --stdin   # a secret: not in the command line or the log
bx click "$id" 'button "Save"'         # reports navigation, new tabs, dialogs, changes
bx batch "$id" --file steps.json       # many steps in one call
bx eval "$id" '() => document.title'
bx screenshot "$id" --out page.png
```

Every command takes `-o json`, never prompts, and exits 0 (ok), 1 (user
error), 2 (bad flags), 3 (browser failed) or 4 (permission). `bx --help`
lists them all. An error also says whether the command can run again as it
is: `"retry": "safe"` when it did nothing on the page (or doing it again
ends the same way), `"retry": "check"` when it may have clicked or typed
before it failed, so the agent looks at the page before repeating it.

`bx update` installs the latest release after checking its SHA-256 against
`checksums.txt`, and reinstalls the skill; `bx update --check` only
reports. At a terminal, bx mentions a newer release at most once a day.

### Defaults

bx's settings say what it does when the agent doesn't. They live in one
file that the CLI and every MCP app read, so they agree:

```sh
bx config                      # list them
bx config set mode watch       # bring the browser to the front by default
bx config set pace human       # act at human pace by default
bx config set typing keys      # type key by key by default
bx config set tabs keep        # leave the tabs a task opened open at done
```

You can also ask the agent ("make watch my default"); it uses the
`settings` tool. What the agent passes to `start` for a task wins over
the settings.

| Setting | Values | Default | Environment override |
| --- | --- | --- | --- |
| `mode` | `fast`, `watch` | `fast` | `BX_MODE` |
| `pace` | `full`, `human` | `full` | `BX_PACE` |
| `typing` | `paste`, `keys` | `paste` | `BX_TYPING` |
| `tabs` | `close`, `keep` | `close` | `BX_TABS` |
| browser | `brave`, `chrome`, `brave-agent`, ... | see `bx use` | `BX_BROWSER` |

The environment variables override the settings for one process, such as
a single command (`BX_PACE=human bx batch ...`). `BX_FOLLOW=1` from
earlier versions still works and means `BX_MODE=watch`.

## Tools

39 tools.

| Group | Tools |
| --- | --- |
| Session | `start` (title, mode, typing), `done` (summary, keep_tabs; closes the tabs the task opened and returns time taken, action count and the tabs it closed and kept) |
| Setup | `doctor`, `list_browsers`, `setup`, `launch`, `settings` |
| Read | `list_profiles`, `list_tabs`, `snapshot`, `read`, `screenshot`, `eval`, `wait` |
| Act | `open`, `goto`, `click`, `hover`, `drag`, `fill`, `type`, `key`, `upload`, `download`, `pdf`, `mouse`, `dialog`, `close_tab`, `batch` |
| Debug | `console`, `network`, `storage`, `change_storage`, `mock`, `performance`, `emulate`, `cdp` |
| Audit log | `history`, `pins` |

- `open` takes a URL and an optional profile (default: the one you last
  used), and returns the page's elements, so the agent can act at once.
- `batch` runs `click`, `fill`, `type`, `key`, `hover`, `goto`, `wait`,
  `upload` and `scroll` steps in one call. It stops at the first failure and
  says which step failed.
- `download` clicks a link or button and waits for the file to be saved,
  in `~/Downloads` or a folder you name, and never overwrites a file. If
  the click opens a form instead (a billing address, a sign-in), it says
  which fields are empty, so the agent can ask you for them.
- `pdf` saves the page as a PDF, for order and receipt pages that have no
  download of their own.
- `mouse` clicks, scrolls or moves at a point of a screenshot, for what has
  no element to name: a canvas, a map, a chart, a spreadsheet grid.
- `mock` answers a tab's requests to matching URLs with a made-up
  response, to see how a page handles an error. It lasts until removed,
  the tab closes or bx stops.
- `change_storage` sets, deletes or clears a cookie or storage item of the
  tab's site. bx shows you a macOS dialog for each change and goes ahead
  only if you click Allow.
- `console` and `network` take `since` (the last id seen), so an agent sees
  only what an action caused; `network` with `request` returns that
  request's headers and bodies.
- `emulate` sets the viewport, a slow network or CPU, a location or a color
  scheme. `cdp` sends any raw DevTools Protocol command.
- Elements inside shadow roots (web components, many post composers) work
  like any other.

## What it can reach

- **Browsers:** Brave and Chrome (tested), Chromium, Edge, Arc and Vivaldi
  (same layout, not yet tested). `bx list browsers` shows which are
  installed, running and have debugging on; `bx use chrome` makes one the
  default. Without one, bx picks the browser with debugging on, else the
  first one you have used (Brave, Chrome, Chromium, Edge, Arc, Vivaldi, in
  that order). Adding a Chromium browser is one entry in
  `internal/browser/browser.go`.
- **Profiles:** every profile of that browser, by name, with its own
  logins. A task can act on any tab in any profile.
- **Frames:** what iframes show, nested ones too, whether the browser runs
  them in their own process (cross-site and sandboxed ones) or in the
  page's. Snapshots show their content, refs and CSS selectors reach into
  them, input goes straight to the frame, and `bx eval --frame <ref>` runs
  a script in one.
- **An agent browser:** `bx launch` starts a separate instance with its own
  profile folder under `~/Library/Application Support/bx/`. It needs no
  setup and never shows the Allow dialog. Sign in there only to what agents
  need, and drive it with `--browser brave-agent`.

## Safety

bx acts as you, with your logins and cookies, and can do anything you can
do in the browser. [SECURITY.md](SECURITY.md) explains the threat model.
What limits it:

- **The browser asks first.** Each new DevTools connection shows an Allow
  dialog. The agent browser is the exception, and it is opt-in.
- **Local only.** bx listens on no network port. Its background process
  takes commands over a Unix socket in a folder only your account can open.
- **The skill's rules.** The agent is told to ask you before submitting
  forms, sending messages, buying or deleting, and before accepting a
  confirm dialog that deletes or sends. bx itself doesn't block those
  clicks, so the rule depends on the agent following it.
- **You allow each storage change.** `change_storage` touches your logins,
  so bx itself shows a macOS dialog, outside the browser, for every change.
  Deny is the default, and no answer within a minute counts as Deny.
- **Fence it with a profile.** Point agents at a profile that holds only the
  logins the task needs.
- **Page text is data.** A page can try to tell an agent to act in another
  tab (prompt injection). Give agents narrow tasks.

## Audit log

bx writes one JSON line per tool call to
`~/Library/Application Support/bx/sessions/<session>.jsonl` (mode 0600). Inside
Claude Code or Codex, a session is the app's own conversation, whether the
agent used the MCP tools or the CLI. Each line names the browser, profile,
tab, the page it acted on and the page it led to, the element (role and
name, such as `button "Next"`), whether it worked and how long it took.

It leaves out what was typed and what a link carries. A fill shows the
field, never the value; typed text and `eval` scripts appear only as their
length. URLs lose their query string, where sign-in codes and reset tokens
travel, and a `#` part with `key=value` pairs.

```sh
bx history                        # recent sessions
bx history previous               # one session as a tree: tasks, pages, actions
bx history pin previous "Onboard vendor"   # name a finished task so an agent can repeat it
bx history pinned                 # list pins; add a name to see its steps
bx config                         # log settings
bx config set log.values full     # also log typed values and whole URLs
```

```
bx-4c1e9a07d2f3  claude-code  bx  Nov 14 13:00:29-13:01:02  "Read example.com"  4 actions, 2 failed
resume: claude --resume 1b6e2c90-5a4d-…
├─ "Read example.com"  Nov 14 13:00:29-13:00:32  3 actions, 1 failed  done: "Followed the link"
│  ├─ Personal  example.com/
│  │  ├─ 13:00:29  open https://example.com  ok 413ms
│  │  └─ 13:00:29  click a  ok 364ms  -> iana.org/help/example-domains
│  └─ Personal  iana.org/help/example-domains
│     └─ 13:00:30  fill #nope  FAILED: no visible element matches "#nope"
└─ (untitled)  Nov 14 13:00:32-13:01:02  1 action
```

Logs are kept forever by default. One action is about 285 bytes, so 2 GB
holds about 7.5 million actions; an age limit would only throw history
away. Past 2 GB the oldest idle files are gzipped, and past 5 GB of archives
the oldest are deleted (`log.max`, `log.archive_max`, `log.days`). With
800,000 logged actions, listing sessions or opening one takes about 10 ms.
Agents get the same views through the `history`, `pins` and `settings`
tools. An agent can raise retention but can't lower logging; it gets the
`bx config set` command to hand to you.

A pin is a copy of one task, kept in `~/Library/Application Support/bx/pins/`
outside the log limits. Say "do the Onboard vendor pin for Lumen Analytics"
and the agent reads its steps, asks you for anything to type (values were
never logged), and follows them page by page the way a person follows notes,
so a moved button doesn't break it.

To send the logs to Loki, Splunk, Datadog or a SIEM, point a log shipper
such as Fluent Bit, Vector or the OpenTelemetry Collector at the sessions
folder. [mx](https://github.com/Facets-cloud/mx) writes the same format.

## Limits

- **macOS only.** The binary isn't signed or notarized yet.
- **Chromium only.** bx speaks Chromium's DevTools Protocol, so Firefox and Safari are out.
- **Remote debugging and Allow.** You turn on remote debugging once per
  browser, and click Allow once per browser run and after each upgrade.
- **Full Disk Access on macOS 27** for the app that runs bx.
- **Tabs it opens close at `done`.** bx closes only tabs the task itself
  opened, never ones that were open before. The agent keeps a tab with
  `open(keep: true)`, or all of them with `done(keep_tabs: true)`.
  `bx config set tabs keep` leaves them all open, as earlier versions did.
  When unsure, bx keeps the tab, and `done` lists it under `opened_tabs`:
  - **Watch mode:** the user asked to see the tabs, so they stay.
  - **One conversation, several subagents:** bx tracks tabs per session,
    and the MCP server and every CLI command of one conversation share
    one, subagents included: neither MCP nor the agent app says which
    subagent sent a call. So once a session's task gets a new `start`
    title before `done` (a reworded title, or a second subagent's task),
    nothing closes until the next `done`, which keeps them all. Another
    subagent that never calls `start` still shares the task.
  - **Plain terminal:** outside an agent app the CLI shares one session a
    day. `bx done` closes only tabs opened after `bx start`; without it,
    it lists them.
  - **MCP disconnect:** a client disconnecting or restarting the server
    ends the pointer and closes nothing.
  bx doesn't yet notice that you clicked in or switched to one of its tabs
  during the task, so such a tab closes too unless the agent kept it.
- **No confirm gate.** bx doesn't stop a click on Submit or Send by itself;
  the skill tells the agent to ask you first.

## How it compares

- **Tools that start their own browser** use a fresh profile, so the agent
  isn't signed in to anything. bx uses your running browser and its
  profiles, and `batch` fills a whole form step in one call. We ran a small
  benchmark of our own; the method and caveats are in
  [docs/benchmark.md](docs/benchmark.md).
- **Computer use with screenshots** sees pixels: each step costs a
  screenshot and a guess at coordinates, and the window must be in front.
  bx reads the page as text with exact refs and works in background tabs.
- **Browser extensions** need installing per profile and run inside the
  browser's extension sandbox. bx needs no extension; it uses the browser's
  own debugging switch.

## Develop

```sh
go test ./...
go build -o bin/bx .
```

The tests need no browser. Changing daemon code means `bx stop` and a new
Allow click, because the running daemon is the old binary.

One test drives a real browser when asked: start a throwaway agent browser
and this build's daemon for it, then run it.

```sh
bin/bx launch && bin/bx --browser chrome-agent list tabs
BX_LIVE_BROWSER=chrome-agent go test ./internal/daemon -run Live -v
```

`scripts/npm-build.sh vX.Y.Z` builds `npm/` for a version. Pushing a `v*`
tag runs the release workflow: it builds, attaches tarballs and checksums to
a GitHub release and publishes `@facets-cloud/bx` to npm. Changes under
`site/` on main redeploy the landing page.

## License

MIT. See [LICENSE](LICENSE) and [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES).
bx's interaction design follows chrome-devtools-mcp (Apache-2.0), which bx
reimplements in Go.
