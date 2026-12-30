package app

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Facets-cloud/bx/internal/daemon"
	"github.com/Facets-cloud/bx/internal/exit"
)

func TestLateLinesInCLIOutput(t *testing.T) {
	late := []string{`+ e9 button "Next"`}
	type result struct {
		URL string `json:"url"`
	}
	cases := []struct {
		name, stdout, stderr string
		json                 bool
		print                func(o out)
	}{
		{"an object gets the field", `{"since_last_reply":["+ e9 button \"Next\""],"url":"u"}`, "", true, func(o out) { o.printJSON(result{"u"}) }},
		{"an eval's own object stays as it is", `{"a":1}`, `{"since_last_reply":["+ e9 button \"Next\""]}`, true, func(o out) { o.printJSON(json.RawMessage(`{"a":1}`)) }},
		{"a list stays a list", `[1]`, `{"since_last_reply":["+ e9 button \"Next\""]}`, true, func(o out) { o.printJSON([]int{1}) }},
		{"an error carries it", "", `{"code":1,"error":"no such element","since_last_reply":["+ e9 button \"Next\""]}`, true, func(o out) { o.fail(exit.New(exit.User, "no such element")) }},
		{"an error carries it and retry", "", `{"code":1,"error":"gone","retry":"safe","since_last_reply":["+ e9 button \"Next\""]}`, true, func(o out) { o.fail(&exit.Error{Code: exit.User, Msg: "gone", Retry: exit.RetrySafe}) }},
		{"text starts with it", "since the last reply:\n  + e9 button \"Next\"\nclicked", "", false, func(o out) { o.done("clicked") }},
	}
	for _, c := range cases {
		var stdout, stderr strings.Builder
		o := out{json: c.json, w: &stdout, errw: &stderr, late: &lateLines{}}
		o.gotLate(late)
		c.print(o)
		o.flushLate()
		got, gotErr := stdout.String(), stderr.String()
		if c.json {
			got = strings.NewReplacer("\n", "", "  ", "", `": `, `":`).Replace(got)
		}
		if strings.TrimSpace(got) != c.stdout || strings.TrimSpace(gotErr) != c.stderr {
			t.Errorf("%s:\nstdout %q\nstderr %q", c.name, got, gotErr)
		}
	}
}

func TestWaitPrintsWhatChanged(t *testing.T) {
	r := daemon.Waited{OK: true, Changes: []string{`+ e9 StaticText "Saved #42"`}}
	for _, c := range []struct {
		name           string
		json, quiet    bool
		r              daemon.Waited
		stdout, stderr string
	}{
		{"text", false, false, r, "condition met\n  + e9 StaticText \"Saved #42\"\n", ""},
		{"json", true, false, r, `{
  "changes": [
    "+ e9 StaticText \"Saved #42\""
  ],
  "message": "condition met",
  "ok": true
}
`, ""},
		{"quiet", false, true, r, "", `{"since_last_reply":["+ e9 StaticText \"Saved #42\""]}` + "\n"},
		{"nothing changed", false, false, daemon.Waited{OK: true}, "condition met\n", ""},
	} {
		var stdout, stderr strings.Builder
		o := out{json: c.json, quiet: c.quiet, w: &stdout, errw: &stderr, late: &lateLines{}}
		printWait(o, c.r)
		o.flushLate()
		if stdout.String() != c.stdout || stderr.String() != c.stderr {
			t.Errorf("%s:\nstdout %q\nstderr %q", c.name, stdout.String(), stderr.String())
		}
	}
}

func TestLateLinesInMCPReply(t *testing.T) {
	texts := func(r map[string]any) (out []string) {
		for _, c := range r["content"].([]any) {
			s, _ := c.(map[string]any)["text"].(string)
			out = append(out, s)
		}
		return out
	}
	c := mcpContent{text: `{"url":"u"}`, late: []string{`title is now "B"`}}
	if got := texts(toolResult(c, nil)); len(got) != 2 || got[0] != "since the last reply:\ntitle is now \"B\"" || got[1] != c.text {
		t.Errorf("reply: %q", got)
	}
	r := toolResult(c, exit.New(exit.User, "gone"))
	if got := texts(r); len(got) != 2 || !strings.HasPrefix(got[0], lateHeader) || !strings.HasPrefix(got[1], "gone") || r["isError"] != true {
		t.Errorf("error reply: %v", r)
	}
	c.late = nil
	if got := texts(toolResult(c, nil)); len(got) != 1 || got[0] != c.text {
		t.Errorf("nothing late, but got %q", got)
	}
}
