package app

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/Facets-cloud/bx/internal/daemon"
	"github.com/Facets-cloud/bx/internal/exit"
)

// actCall sends an action op with the timeout and prints its ActResult.
func actCall(e env, op string, args map[string]string, msg string) error {
	t, err := e.a.timeout()
	if err != nil {
		return err
	}
	args["timeout"] = t
	var r daemon.ActResult
	if err := e.call(op, args, &r); err != nil {
		return err
	}
	printAct(e.o, r, msg)
	return nil
}

// printAct says what the action did and what changed after it.
func printAct(o out, r daemon.ActResult, msg string) {
	switch {
	case o.quiet:
	case o.json:
		o.printJSON(r)
	default:
		fmt.Fprintln(o.w, msg)
		if r.Dialog != nil {
			fmt.Fprintf(o.w, "a %s dialog opened: %q (answer it with bx dialog <tab> accept|dismiss)\n", r.Dialog.Type, r.Dialog.Message)
			return
		}
		if r.Navigated {
			fmt.Fprintf(o.w, "navigated to %s (%s)\n", r.URL, r.Title)
		}
		for _, t := range r.NewTabs {
			fmt.Fprintln(o.w, "opened tab", t)
		}
	}
}

func cmdClick(e env) error {
	if err := need(e.pos, 2, "bx click <tab> <element> [--double]"); err != nil {
		return err
	}
	args := map[string]string{"tab": e.pos[0], "selector": e.pos[1]}
	if e.a.has("double") {
		args["double"] = "true"
	}
	return actCall(e, "click", args, "clicked "+e.pos[1])
}

func cmdHover(e env) error {
	if err := need(e.pos, 2, "bx hover <tab> <element>"); err != nil {
		return err
	}
	return actCall(e, "hover", map[string]string{"tab": e.pos[0], "selector": e.pos[1]}, "hovering over "+e.pos[1])
}

func cmdDrag(e env) error {
	if err := need(e.pos, 3, "bx drag <tab> <from> <to>"); err != nil {
		return err
	}
	return actCall(e, "drag", map[string]string{"tab": e.pos[0], "from": e.pos[1], "to": e.pos[2]}, "dragged "+e.pos[1]+" to "+e.pos[2])
}

func cmdFill(e env) error {
	usage := "bx fill <tab> <element> <value> [<element> <value> ...] | bx fill <tab> <element> --stdin"
	args := map[string]string{}
	var pairs [][2]string
	if e.a.has("stdin") {
		if len(e.pos) != 2 {
			return exit.New(exit.Validation, "usage: %s (with --stdin, one element and no value)", usage)
		}
		v, err := stdinValue(os.Stdin)
		if err != nil {
			return err
		}
		// The daemon logs a secret value by its length only. A daemon from
		// before --stdin ignores the mark and, under log.values full, logs
		// the value in full. A release build replaces an older daemon before
		// it sends anything (daemon.replaceOlder); only a dev build meets one.
		pairs, args["secret"] = [][2]string{{e.pos[1], v}}, "true"
	} else {
		if len(e.pos) < 3 || len(e.pos)%2 != 1 {
			return exit.New(exit.Validation, "usage: %s", usage)
		}
		for i := 1; i < len(e.pos); i += 2 {
			pairs = append(pairs, [2]string{e.pos[i], e.pos[i+1]})
		}
	}
	b, _ := json.Marshal(pairs)
	args["tab"], args["pairs"] = e.pos[0], string(b)
	return actCall(e, "fill", args, fmt.Sprintf("filled %d field(s)", len(pairs)))
}

func cmdType(e env) error {
	usage := "bx type <tab> <text> [--into <el>] [--submit <key>] | bx type <tab> --stdin [--into <el>] [--submit <key>]"
	args := map[string]string{"selector": e.a.flags["into"], "submit": e.a.flags["submit"]}
	if e.a.has("stdin") {
		if len(e.pos) == 2 {
			return exit.New(exit.Validation, "give the text as an argument or with --stdin, not both")
		}
		if err := need(e.pos, 1, usage); err != nil {
			return err
		}
		text, err := stdinValue(os.Stdin)
		if err != nil {
			return err
		}
		args["text"], args["secret"] = text, "true" // see cmdFill
	} else {
		if err := need(e.pos, 2, usage); err != nil {
			return err
		}
		args["text"] = e.pos[1]
	}
	args["tab"] = e.pos[0]
	return actCall(e, "type", args, "typed")
}

// maxStdin bounds a value read with --stdin.
const maxStdin = 1 << 20

// stdinValue reads the value of --stdin from f. Piped in, a password stays
// out of the command line, where other programs can read it (ps). One
// final newline, as echo and <<< add, is dropped; to end with a newline,
// send two.
func stdinValue(f *os.File) (string, error) {
	if isTerminal(f) {
		return "", exit.New(exit.Validation, `--stdin reads the value from a pipe, such as: printf '%%s' "$PASSWORD" | bx fill <tab> <element> --stdin`)
	}
	// Room for a final \r\n past the limit, which isn't part of the value.
	b, err := io.ReadAll(io.LimitReader(f, maxStdin+3))
	if err != nil {
		return "", exit.New(exit.User, "read stdin: %v", err)
	}
	s := string(b)
	if strings.HasSuffix(s, "\n") {
		s = strings.TrimSuffix(strings.TrimSuffix(s, "\n"), "\r")
	}
	if len(s) > maxStdin {
		return "", exit.New(exit.Validation, "the value on stdin is over 1 MiB")
	}
	if s == "" {
		return "", exit.New(exit.Validation, "--stdin got no value: nothing was piped in (an unset variable?)")
	}
	return s, nil
}

func cmdKey(e env) error {
	if err := need(e.pos, 2, "bx key <tab> <key> (such as Enter, Escape, Control+A)"); err != nil {
		return err
	}
	return actCall(e, "key", map[string]string{"tab": e.pos[0], "keys": e.pos[1]}, "pressed "+e.pos[1])
}

func cmdUpload(e env) error {
	if len(e.pos) < 3 {
		return exit.New(exit.Validation, "usage: bx upload <tab> <element> <file> [<file> ...]")
	}
	b, _ := json.Marshal(e.pos[2:])
	return actCall(e, "upload", map[string]string{"tab": e.pos[0], "selector": e.pos[1], "files": string(b)}, "uploaded")
}

func cmdDownload(e env) error {
	if err := need(e.pos, 2, "bx download <tab> <element> [--out <dir>] [--name <file>]"); err != nil {
		return err
	}
	t, err := e.a.timeout()
	if err != nil {
		return err
	}
	var r daemon.Downloaded
	if err := e.call("download", map[string]string{"tab": e.pos[0], "selector": e.pos[1],
		"dir": e.a.flags["out"], "name": e.a.flags["name"], "timeout": t}, &r); err != nil {
		return err
	}
	if e.o.json {
		e.o.printJSON(r)
		return nil
	}
	printAct(e.o, r.ActResult, fmt.Sprintf("saved %s (%d bytes)", r.File, r.Bytes))
	return nil
}

func cmdPDF(e env) error {
	if err := need(e.pos, 1, "bx pdf <tab> [--out <dir>] [--name <file>]"); err != nil {
		return err
	}
	t, err := e.a.timeout()
	if err != nil {
		return err
	}
	var r daemon.Saved
	if err := e.call("pdf", map[string]string{"tab": e.pos[0], "dir": e.a.flags["out"], "name": e.a.flags["name"], "timeout": t}, &r); err != nil {
		return err
	}
	if e.o.json {
		e.o.printJSON(r)
	} else if !e.o.quiet {
		fmt.Fprintf(e.o.w, "saved %s (%d bytes)\n", r.File, r.Bytes)
	}
	return nil
}

func cmdMouse(e env) error {
	usage := "bx mouse <tab> click|double|right|move|wheel <x> <y> [<dx> <dy>]  (screenshot pixels)"
	if len(e.pos) != 4 && len(e.pos) != 6 {
		return exit.New(exit.Validation, "usage: %s", usage)
	}
	a := map[string]string{"tab": e.pos[0], "action": e.pos[1], "x": e.pos[2], "y": e.pos[3]}
	if len(e.pos) == 6 {
		a["dx"], a["dy"] = e.pos[4], e.pos[5]
	}
	return actCall(e, "mouse", a, e.pos[1]+" at "+e.pos[2]+","+e.pos[3])
}

func cmdMock(e env) error {
	if len(e.pos) < 1 || len(e.pos) > 2 {
		return exit.New(exit.Validation, "usage: bx mock <tab> <url-pattern> [--status <n>] [--body <text>] [--type <content-type>] | --remove [<url-pattern>]")
	}
	a := map[string]string{"tab": e.pos[0], "status": e.a.flags["status"], "body": e.a.flags["body"],
		"content_type": e.a.flags["type"], "remove": strconv.FormatBool(e.a.flags["remove"] == "true")}
	if len(e.pos) > 1 {
		a["url"] = e.pos[1]
	}
	var r daemon.Mocks
	if err := e.call("mock", a, &r); err != nil {
		return err
	}
	switch {
	case e.o.json:
		e.o.printJSON(r)
	case e.o.quiet:
	case len(r.Mocks) == 0:
		fmt.Fprintln(e.o.w, "no mocks on this tab")
	default:
		for _, m := range r.Mocks {
			fmt.Fprintf(e.o.w, "%s -> %d %s\n", m.URL, m.Status, m.ContentType)
		}
	}
	return nil
}

func cmdGoto(e env) error {
	if err := need(e.pos, 2, "bx goto <tab> <url|back|forward|reload>"); err != nil {
		return err
	}
	return actCall(e, "goto", map[string]string{"tab": e.pos[0], "url": e.pos[1]}, "went to "+e.pos[1])
}

func cmdDialog(e env) error {
	if err := need(e.pos, 2, "bx dialog <tab> accept|dismiss [--text <reply>]"); err != nil {
		return err
	}
	if e.pos[1] != "accept" && e.pos[1] != "dismiss" {
		return exit.New(exit.Validation, "the dialog answer must be accept or dismiss")
	}
	var d daemon.Dialog
	if err := e.call("dialog", map[string]string{"tab": e.pos[0], "action": e.pos[1], "text": e.a.flags["text"]}, &d); err != nil {
		return err
	}
	switch {
	case e.o.quiet:
	case e.o.json:
		e.o.printJSON(map[string]any{"answered": e.pos[1], "dialog": d})
	default:
		fmt.Fprintf(e.o.w, "%sed the %s dialog %q\n", strings.TrimSuffix(e.pos[1], "e"), d.Type, d.Message)
	}
	return nil
}

func cmdFront(e env) error {
	if err := need(e.pos, 1, "bx front <tab>"); err != nil {
		return err
	}
	if err := e.call("front", map[string]string{"tab": e.pos[0]}, nil); err != nil {
		return err
	}
	e.o.done("brought " + e.pos[0] + " to the front")
	return nil
}

func cmdSnapshot(e env) error {
	if err := need(e.pos, 1, "bx snapshot <tab> [--interactive] [--within <ref>] [--out <file>]"); err != nil {
		return err
	}
	t, err := e.a.timeout()
	if err != nil {
		return err
	}
	var s daemon.Snapshot
	if err := e.call("snapshot", map[string]string{"tab": e.pos[0], "timeout": t}, &s); err != nil {
		return err
	}
	if s, err = s.Filter(e.a.flags["within"], e.a.has("interactive")); err != nil {
		return err
	}
	text := s.Text()
	if path := e.a.flags["out"]; path != "" {
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			return exit.New(exit.User, "write %s: %v", path, err)
		}
		switch {
		case e.o.quiet:
		case e.o.json:
			e.o.printJSON(map[string]any{"path": path, "nodes": len(s.Nodes)})
		default:
			fmt.Fprintf(e.o.w, "%s (%d elements)\n", path, len(s.Nodes))
		}
		return nil
	}
	if e.o.json {
		e.o.printJSON(s)
	} else {
		fmt.Fprint(e.o.w, text)
	}
	return nil
}

func cmdEval(e env) error {
	src, err := evalScript(e)
	if err != nil {
		return err
	}
	t, err := e.a.timeout()
	if err != nil {
		return err
	}
	var res json.RawMessage
	if err := e.call("eval", map[string]string{"tab": e.pos[0], "script": src, "frame": e.a.flags["frame"], "timeout": t}, &res); err != nil {
		return err
	}
	e.o.printJSON(res)
	return nil
}

// evalScript takes the script from the argument or from --file.
func evalScript(e env) (string, error) {
	usage := "usage: bx eval <tab> '<js expression or function>' | bx eval <tab> --file <script.js>"
	file := e.a.flags["file"]
	switch {
	case file == "" && len(e.pos) == 2:
		return e.pos[1], nil
	case file != "" && len(e.pos) == 1:
		b, err := os.ReadFile(file)
		if err != nil {
			return "", exit.New(exit.User, "read %s: %v", file, err)
		}
		return string(b), nil
	}
	return "", exit.New(exit.Validation, "%s", usage)
}

func cmdWait(e env) error {
	if err := need(e.pos, 1, "bx wait <tab> --text <text> | --selector <element> [--gone]"); err != nil {
		return err
	}
	t, err := e.a.timeout()
	if err != nil {
		return err
	}
	args := map[string]string{"tab": e.pos[0], "text": e.a.flags["text"], "selector": e.a.flags["selector"], "timeout": t}
	if e.a.has("gone") {
		args["gone"] = "true"
	}
	var r daemon.Waited
	if err := e.call("wait", args, &r); err != nil {
		return err
	}
	printWait(e.o, r)
	return nil
}

// printWait says the condition is met, and what the page did. With --quiet
// the changes go to stderr, as late ones do: no later reply has them.
func printWait(o out, r daemon.Waited) {
	switch {
	case len(r.Changes) == 0:
		o.done("condition met")
	case o.quiet:
		o.gotLate(r.Changes)
	case o.json:
		o.printJSON(map[string]any{"ok": true, "message": "condition met", "changes": r.Changes})
	default:
		fmt.Fprintf(o.w, "condition met\n  %s\n", strings.Join(r.Changes, "\n  "))
	}
}

// cmdBatch runs a JSON list of steps on one tab in one call.
func cmdBatch(e env) error {
	usage := `usage: bx batch <tab> '[{"action":"click","element":"e12"}, ...]' | bx batch <tab> --file <steps.json>`
	steps := ""
	switch file := e.a.flags["file"]; {
	case file == "" && len(e.pos) == 2:
		steps = e.pos[1]
	case file != "" && len(e.pos) == 1:
		b, err := os.ReadFile(file)
		if err != nil {
			return exit.New(exit.User, "read %s: %v", file, err)
		}
		steps = string(b)
	default:
		return exit.New(exit.Validation, "%s", usage)
	}
	t, err := e.a.timeout()
	if err != nil {
		return err
	}
	var res daemon.BatchResult
	if err := e.call("batch", map[string]string{"tab": e.pos[0], "steps": steps, "timeout": t}, &res); err != nil {
		return err
	}
	e.o.printJSON(res)
	if res.Failed != nil {
		retry := res.Retry
		if retry == "" { // a daemon from before retry
			retry = exit.RetryCheck
		}
		return &exit.Error{Code: exit.User, Msg: fmt.Sprintf("step %d failed: %s", *res.Failed+1, res.Error), Retry: retry}
	}
	return nil
}
