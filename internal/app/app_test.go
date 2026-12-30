package app

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/Facets-cloud/bx/internal/exit"
)

func TestParseArgs(t *testing.T) {
	a, err := parseArgs([]string{"list", "tabs", "--profile", "Client", "-o=json", "-q"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(a.pos, " ") != "list tabs" || a.flags["profile"] != "Client" || a.flags["output"] != "json" || !a.has("quiet") {
		t.Fatalf("got %+v", a)
	}
	// "--" lets a value that starts with "-" through as a positional word.
	a, err = parseArgs([]string{"fill", "T1", "#n", "--", "-5"})
	if err != nil || len(a.pos) != 4 || a.pos[3] != "-5" {
		t.Fatalf("got %+v, %v", a, err)
	}
	for _, bad := range [][]string{{"--nope"}, {"--profile"}, {"--yes=1"}} {
		if _, err := parseArgs(bad); exit.CodeOf(err) != exit.Validation {
			t.Errorf("parseArgs(%v): want validation error, got %v", bad, err)
		}
	}
}

func TestTimeout(t *testing.T) {
	a, _ := parseArgs([]string{"--timeout", "2m"})
	if v, err := a.timeout(); err != nil || v != "2m" {
		t.Fatalf("got %q, %v", v, err)
	}
	for _, bad := range []string{"soon", "-1s", "0s"} {
		a, _ := parseArgs([]string{"--timeout=" + bad})
		if _, err := a.timeout(); exit.CodeOf(err) != exit.Validation {
			t.Errorf("timeout %q: want validation error", bad)
		}
	}
}

// run runs the CLI with JSON output and returns the exit code and stderr.
func run(t *testing.T, argv ...string) (int, map[string]any) {
	t.Helper()
	a, err := parseArgs(append(argv, "-o", "json"))
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	o := out{json: true, w: &stdout, errw: &stderr}
	e := env{a: a, o: o}
	err = e.dispatch()
	if err == nil {
		return 0, nil
	}
	code := o.fail(err)
	var body map[string]any
	if err := json.Unmarshal(stderr.Bytes(), &body); err != nil {
		t.Fatalf("stderr is not JSON: %q", stderr.String())
	}
	return code, body
}

// These fail before any browser or daemon is contacted.
func TestValidationExitCodes(t *testing.T) {
	cases := [][]string{
		{"frobnicate"},
		{"close", "tab", "T1"},                         // no --yes
		{"open", "--", "--renderer-cmd-prefix=x"},      // flag-like URL past the parser
		{"open", "example.com", "--profile", "Facets"}, // no scheme
		{"click", "T1"},                                // missing selector
		{"read", "T1", "--timeout", "never"},
		{"cdp"},
		{"list", "tabs", "extra"},
		{"fill", "T1", "e3"},                  // element without a value
		{"fill", "T1", "e3", "a", "e4"},       // odd pair
		{"dialog", "T1", "maybe"},             // not accept|dismiss
		{"eval", "T1"},                        // no script
		{"eval", "T1", "1", "--file", "x.js"}, // both
		{"upload", "T1", "e2"},                // no file
		{"key", "T1"},
		{"goto", "T1"},
		{"wait"},
		{"drag", "T1", "e1"},
	}
	for _, c := range cases {
		code, body := run(t, c...)
		if code != exit.Validation {
			t.Errorf("%v: exit %d, want %d (%v)", c, code, exit.Validation, body)
		}
		if body["code"] != float64(exit.Validation) || body["error"] == "" {
			t.Errorf("%v: JSON error body %v", c, body)
		}
		if body["retry"] != exit.RetrySafe { // nothing reached the page
			t.Errorf("%v: retry %v, want safe", c, body["retry"])
		}
	}
}

// With --stdin, fill and type take the value from stdin, never from an
// argument as well. These fail before stdin is read.
func TestStdinArgs(t *testing.T) {
	if a, err := parseArgs([]string{"fill", "T1", "e3", "--stdin"}); err != nil || !a.has("stdin") || len(a.pos) != 3 {
		t.Fatalf("got %+v, %v", a, err)
	}
	for _, c := range [][]string{
		{"fill", "T1", "e3", "pw", "--stdin"},      // a value as well
		{"fill", "T1", "e3", "x", "e4", "--stdin"}, // more than one element
		{"fill", "T1", "--stdin"},                  // no element
		{"type", "T1", "hello", "--stdin"},         // text as well
		{"type", "--stdin"},                        // no tab
	} {
		if code, body := run(t, c...); code != exit.Validation {
			t.Errorf("%v: exit %d (%v)", c, code, body)
		}
	}
	if _, body := run(t, "type", "T1", "hello", "--stdin"); !strings.Contains(body["error"].(string), "not both") {
		t.Errorf("type with text and --stdin: %v", body["error"])
	}
}

func TestStdinValue(t *testing.T) {
	from := func(s string) (string, error) {
		t.Helper()
		f, err := os.CreateTemp(t.TempDir(), "stdin")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.WriteString(s); err != nil {
			t.Fatal(err)
		}
		if _, err := f.Seek(0, 0); err != nil {
			t.Fatal(err)
		}
		return stdinValue(f)
	}
	for in, want := range map[string]string{
		"hunter2":          "hunter2",
		"hunter2\n":        "hunter2", // echo's newline
		"hunter2\r\n":      "hunter2",
		"line 1\nline 2\n": "line 1\nline 2",
		"ends in one\n\n":  "ends in one\n", // two keep one
		" spaced \n":       " spaced ",
		"-1 day\n":         "-1 day",
	} {
		if got, err := from(in); err != nil || got != want {
			t.Errorf("stdinValue(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	// The limit is on the value: the newline echo adds doesn't count.
	full := strings.Repeat("x", maxStdin)
	for _, in := range []string{full, full + "\n", full + "\r\n"} {
		if got, err := from(in); err != nil || got != full {
			t.Errorf("stdinValue(1 MiB + %q) = %d bytes, %v; want the 1 MiB value", in[maxStdin:], len(got), err)
		}
	}
	for _, bad := range []string{"", "\n", strings.Repeat("x", maxStdin+1), full + "x\n", full + "\n\n"} {
		if _, err := from(bad); exit.CodeOf(err) != exit.Validation {
			t.Errorf("stdinValue(%d bytes): want a validation error, got %v", len(bad), err)
		}
	}
}

// fail says in JSON whether the command can run again as it is, and in
// text warns when it may have acted.
func TestFailRetry(t *testing.T) {
	var b bytes.Buffer
	o := out{json: true, errw: &b}
	o.fail(&exit.Error{Code: exit.Upstream, Msg: "the tab crashed", Retry: exit.RetryCheck})
	o.fail(exit.New(exit.User, "read x.js: no such file")) // not known
	var check, unknown map[string]any
	dec := json.NewDecoder(&b)
	if dec.Decode(&check) != nil || dec.Decode(&unknown) != nil {
		t.Fatalf("not JSON: %q", b.String())
	}
	if check["retry"] != exit.RetryCheck {
		t.Errorf("got %v", check)
	}
	if _, ok := unknown["retry"]; ok {
		t.Errorf("an unknown retry was printed: %v", unknown)
	}
	b.Reset()
	out{errw: &b}.fail(&exit.Error{Code: exit.Upstream, Msg: "the tab crashed", Retry: exit.RetryCheck})
	if !strings.Contains(b.String(), "look at the page before running it again") {
		t.Errorf("text: %q", b.String())
	}
	b.Reset()
	out{errw: &b}.fail(&exit.Error{Code: exit.User, Msg: "e9 is gone", Retry: exit.RetrySafe})
	if b.String() != "bx: e9 is gone\n" {
		t.Errorf("a safe error in text should read as before: %q", b.String())
	}
}

func TestToolErrorRetry(t *testing.T) {
	text := func(err error) string {
		return toolError(err)["content"].([]any)[0].(map[string]any)["text"].(string)
	}
	if got := text(&exit.Error{Code: exit.User, Msg: "e9 is gone", Retry: exit.RetrySafe}); got != "e9 is gone (exit code 1; safe to retry)" {
		t.Errorf("safe: %q", got)
	}
	if got := text(&exit.Error{Code: exit.Upstream, Msg: "the tab crashed", Retry: exit.RetryCheck}); !strings.Contains(got, "look at the page before retrying") {
		t.Errorf("check: %q", got)
	}
	if got := text(exit.New(exit.User, "x")); got != "x (exit code 1)" {
		t.Errorf("unknown: %q", got)
	}
}

func TestDispatchPrefersTwoWordCommands(t *testing.T) {
	a, _ := parseArgs([]string{"version"})
	var stdout bytes.Buffer
	e := env{a: a, o: out{w: &stdout}}
	if err := e.dispatch(); err != nil || strings.TrimSpace(stdout.String()) != Version {
		t.Fatalf("version: %q, %v", stdout.String(), err)
	}
}

func TestDoneAndQuiet(t *testing.T) {
	var b bytes.Buffer
	out{w: &b}.done("clicked x")
	out{w: &b, quiet: true}.done("hidden")
	out{w: &b, json: true}.done("ignored")
	if got := b.String(); got != "clicked x\n{\n  \"message\": \"ignored\",\n  \"ok\": true\n}\n" {
		t.Fatalf("got %q", got)
	}
}

func TestClip(t *testing.T) {
	if clip("abcdef", 4) != "abc…" || clip("abc", 4) != "abc" {
		t.Fatal("clip")
	}
}
