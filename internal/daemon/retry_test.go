package daemon

import (
	"bufio"
	"errors"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Facets-cloud/bx/internal/browser"
	"github.com/Facets-cloud/bx/internal/exit"
)

func TestUnsent(t *testing.T) {
	if unsent(nil) != nil {
		t.Fatal("nil stays nil")
	}
	orig := exit.New(exit.User, "no tab")
	err := unsent(orig)
	if exit.CodeOf(err) != exit.User || err.Error() != "no tab" || exit.RetryOf(err) != exit.RetrySafe {
		t.Fatalf("got %v, code %d, retry %q", err, exit.CodeOf(err), exit.RetryOf(err))
	}
	if orig.Retry != "" {
		t.Fatal("unsent changed the error it was given")
	}
	err = unsent(errors.New("boom"))
	if exit.CodeOf(err) != exit.Upstream || err.Error() != "boom" || exit.RetryOf(err) != exit.RetrySafe {
		t.Fatalf("plain error: %v", err)
	}
	// The mark survives the wrappers actions put around their errors.
	if exit.RetryOf(tabErr(unsent(exit.New(exit.User, "gone")), "click", "e1", time.Second)) != exit.RetrySafe {
		t.Error("tabErr dropped the mark")
	}
	if exit.RetryOf(upstream("press", unsent(exit.New(exit.User, "gone")))) != exit.RetrySafe {
		t.Error("upstream dropped the mark")
	}
}

func TestRetryFor(t *testing.T) {
	plain := exit.New(exit.Upstream, "the tab crashed")
	cases := []struct {
		op   string
		a    map[string]string
		err  error
		want string
	}{
		{"read", nil, plain, exit.RetrySafe},          // only reads
		{"hover", nil, plain, exit.RetrySafe},         // only moves the pointer
		{"fill", nil, plain, exit.RetryCheck},         // may have clicked in, or fired change
		{"fill", nil, unsent(plain), exit.RetrySafe},  // the field wasn't there
		{"click", nil, plain, exit.RetryCheck},        // may have clicked
		{"click", nil, unsent(plain), exit.RetrySafe}, // failed before clicking
		{"click", nil, nil, exit.RetryCheck},          // no answer at all
		{"type", nil, exit.New(exit.Validation, "bad key"), exit.RetrySafe},
		{"fill", nil, acted(exit.New(exit.Validation, "not true or false")), exit.RetryCheck}, // a field before it was filled
		{"open", nil, exit.New(exit.Permission, "nobody clicked Allow"), exit.RetrySafe},
		{"eval", nil, exit.New(exit.User, "script threw: x"), exit.RetryCheck},
		{"goto", map[string]string{"url": "https://a.test/"}, plain, exit.RetrySafe},
		{"goto", map[string]string{"url": "back"}, plain, exit.RetryCheck},
		{"goto", map[string]string{"url": "reload"}, unsent(plain), exit.RetrySafe},
		{"batch", nil, plain, exit.RetryCheck},
	}
	for _, c := range cases {
		if got := retryFor(c.op, c.a, c.err); got != c.want {
			t.Errorf("retryFor(%s, %v, %v) = %s, want %s", c.op, c.a, c.err, got, c.want)
		}
	}
}

func TestBatchRetry(t *testing.T) {
	gone := unsent(exit.New(exit.User, "e9 is no longer on the page"))
	crashed := exit.New(exit.Upstream, "the tab crashed")
	cases := []struct {
		ran    []Step
		failed Step
		err    error
		want   string
	}{
		{nil, Step{Action: "click"}, gone, exit.RetrySafe},
		{nil, Step{Action: "click"}, crashed, exit.RetryCheck},
		{[]Step{{Action: "hover"}, {Action: "wait"}, {Action: "goto", URL: "https://a.test/"}}, Step{Action: "click"}, gone, exit.RetrySafe},
		{[]Step{{Action: "fill"}}, Step{Action: "click"}, gone, exit.RetryCheck},   // the fill may have fired change
		{[]Step{{Action: "scroll"}}, Step{Action: "click"}, gone, exit.RetryCheck}, // scrolled to the end: more may have loaded
		{[]Step{{Action: "click"}}, Step{Action: "fill"}, gone, exit.RetryCheck},
		{[]Step{{Action: "goto", URL: "back"}}, Step{Action: "click"}, gone, exit.RetryCheck},
		{[]Step{{Action: "fill"}}, Step{Action: "type"}, crashed, exit.RetryCheck},
	}
	for i, c := range cases {
		if got := batchRetry(c.ran, c.failed, c.err); got != c.want {
			t.Errorf("case %d: got %s, want %s", i, got, c.want)
		}
	}
}

// TestCallRetry runs Call against a fake daemon socket, for the cases the
// client judges itself: no daemon, an older daemon, and no answer.
func TestCallRetry(t *testing.T) {
	home, err := os.MkdirTemp("/tmp", "bxt") // short: a socket path is limited to 104 bytes
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(home)
	t.Setenv("HOME", home)
	t.Setenv("BX_SESSION", "test")

	if err := Call("fake", Request{Op: "click"}, nil, false); exit.RetryOf(err) != exit.RetrySafe {
		t.Fatalf("no daemon: %v, retry %q", err, exit.RetryOf(err))
	}

	sock, _, _, err := paths("fake")
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	answer := make(chan string, 1) // the reply to the next request; "" closes without one
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = bufio.NewReader(c).ReadString('\n')
			if a := <-answer; a != "" {
				_, _ = c.Write([]byte(a + "\n"))
			}
			c.Close()
		}
	}()
	cases := []struct {
		op, reply, want string
	}{
		{"click", `{"error":"x","code":3,"retry":"check"}`, exit.RetryCheck},
		{"click", `{"error":"x","code":1,"retry":"safe"}`, exit.RetrySafe},
		{"click", `{"error":"x","code":3}`, exit.RetryCheck}, // an older daemon: by the op
		{"read", `{"error":"x","code":3}`, exit.RetrySafe},
		{"click", `{"error":"x","code":2}`, exit.RetrySafe},
		{"click", "", exit.RetryCheck}, // the daemon took the request and died
		{"snapshot", "", exit.RetrySafe},
		{"nope", `{"error":"unknown daemon op \"nope\"","code":2}`, exit.RetrySafe},
	}
	for _, c := range cases {
		answer <- c.reply
		err := Call("fake", Request{Op: c.op}, nil, false)
		if err == nil || exit.RetryOf(err) != c.want {
			t.Errorf("%s with reply %q: got %v, retry %q, want %s", c.op, c.reply, err, exit.RetryOf(err), c.want)
		}
	}
}

// A value piped in with --stdin is logged by length only, even when the
// log keeps typed values.
func TestSecretValuesStayOutOfTheLog(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c := LoadConfig()
	if err := c.Set("log.values", "full", false); err != nil { // as the user
		t.Fatal(err)
	}
	if err := SaveConfig(c); err != nil {
		t.Fatal(err)
	}
	s := &server{b: browser.Browser{Name: "brave"}, lastURL: map[string]string{}}
	s.audit(Request{Op: "fill", Args: map[string]string{"session": "sec", "pairs": `[["e3","hunter2"]]`, "secret": "true"}}, "", nil, nil, 0)
	s.audit(Request{Op: "type", Args: map[string]string{"session": "sec", "text": "pa55word", "secret": "true"}}, "", nil, nil, 0)
	s.audit(Request{Op: "fill", Args: map[string]string{"session": "sec", "pairs": `[["e4","visible"]]`}}, "", nil, nil, 0)
	p, err := logPath("sec")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	log := string(raw)
	if strings.Contains(log, "hunter2") || strings.Contains(log, "pa55word") {
		t.Errorf("a secret reached the log:\n%s", log)
	}
	if !strings.Contains(log, "visible") {
		t.Errorf("log.values full stopped logging other values:\n%s", log)
	}
}
