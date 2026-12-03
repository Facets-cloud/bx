package app

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Facets-cloud/bx/internal/daemon"
	"github.com/Facets-cloud/bx/internal/exit"
)

// absPath makes a path from the command line absolute, against this
// command's folder. The daemon that reads or writes it runs in the folder of
// whichever command started it, where a relative path means another file.
// An empty path stays empty: the daemon's default.
func absPath(p string) (string, error) {
	if p == "" {
		return "", nil
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", exit.New(exit.User, "%s: %v", p, err)
	}
	return abs, nil
}

// absStepFiles makes the files of a batch's upload steps absolute (see
// absPath). Steps that aren't valid JSON go to the daemon as they are, for
// it to say what is wrong; steps without files go unchanged.
func absStepFiles(steps string) (string, error) {
	var ss []map[string]json.RawMessage
	if json.Unmarshal([]byte(steps), &ss) != nil {
		return steps, nil
	}
	changed := false
	for _, s := range ss {
		var files []string
		if json.Unmarshal(s["files"], &files) != nil || len(files) == 0 {
			continue
		}
		for i, f := range files {
			p, err := absPath(f)
			if err != nil {
				return "", err
			}
			files[i] = p
		}
		s["files"], _ = json.Marshal(files)
		changed = true
	}
	if !changed {
		return steps, nil
	}
	b, _ := json.Marshal(ss)
	return string(b), nil
}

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
	usage := "bx fill <tab> <element> <value> [<element> <value> ...]"
	if len(e.pos) < 3 || len(e.pos)%2 != 1 {
		return exit.New(exit.Validation, "usage: %s", usage)
	}
	var pairs [][2]string
	for i := 1; i < len(e.pos); i += 2 {
		pairs = append(pairs, [2]string{e.pos[i], e.pos[i+1]})
	}
	b, _ := json.Marshal(pairs)
	return actCall(e, "fill", map[string]string{"tab": e.pos[0], "pairs": string(b)}, fmt.Sprintf("filled %d field(s)", len(pairs)))
}

func cmdType(e env) error {
	if err := need(e.pos, 2, "bx type <tab> <text> [--into <el>] [--submit <key>]"); err != nil {
		return err
	}
	return actCall(e, "type", map[string]string{"tab": e.pos[0], "selector": e.a.flags["into"], "text": e.pos[1], "submit": e.a.flags["submit"]}, "typed")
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
	files := make([]string, 0, len(e.pos)-2)
	for _, f := range e.pos[2:] {
		p, err := absPath(f)
		if err != nil {
			return err
		}
		files = append(files, p)
	}
	b, _ := json.Marshal(files)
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
	dir, err := absPath(e.a.flags["out"])
	if err != nil {
		return err
	}
	var r daemon.Downloaded
	if err := e.call("download", map[string]string{"tab": e.pos[0], "selector": e.pos[1],
		"dir": dir, "name": e.a.flags["name"], "timeout": t}, &r); err != nil {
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
	dir, err := absPath(e.a.flags["out"])
	if err != nil {
		return err
	}
	var r daemon.Saved
	if err := e.call("pdf", map[string]string{"tab": e.pos[0], "dir": dir, "name": e.a.flags["name"], "timeout": t}, &r); err != nil {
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
	if err := e.call("wait", args, nil); err != nil {
		return err
	}
	e.o.done("condition met")
	return nil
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
	if steps, err = absStepFiles(steps); err != nil {
		return err
	}
	var res daemon.BatchResult
	if err := e.call("batch", map[string]string{"tab": e.pos[0], "steps": steps, "timeout": t}, &res); err != nil {
		return err
	}
	e.o.printJSON(res)
	if res.Failed != nil {
		return exit.New(exit.User, "step %d failed: %s", *res.Failed+1, res.Error)
	}
	return nil
}
