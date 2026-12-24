package daemon

import (
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/chromedp/cdproto/target"
)

// tabServer is a server without a browser that records the tabs a task's
// end closes.
func tabServer(t *testing.T) (*server, *[]target.ID) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	var closed []target.ID
	s := &server{tasks: map[string]*task{}, sessions: map[target.ID]*tabSession{},
		closeFn: func(id target.ID) error { closed = append(closed, id); return nil }}
	return s, &closed
}

func ids(tabs []Tab) []target.ID {
	out := []target.ID{}
	for _, t := range tabs {
		out = append(out, target.ID(t.ID))
	}
	return out
}

func finishTask(t *testing.T, s *server, session, tabs string, keepAll bool) TaskSummary {
	t.Helper()
	res, err := s.finish(map[string]string{"session": session, "summary": "did it", "tabs": tabs, "keep_tabs": strconv.FormatBool(keepAll)})
	if err != nil {
		t.Fatal(err)
	}
	return res.(TaskSummary)
}

func TestDoneClosesTheTabsTheTaskOpened(t *testing.T) {
	s, closed := tabServer(t)
	tk := s.taskFor("a")
	tk.noteOpened("t1", false)
	tk.noteOpened("t2", false)
	sum := finishTask(t, s, "a", tabsClose, false)
	if want := []target.ID{"t1", "t2"}; !slices.Equal(*closed, want) || !slices.Equal(ids(sum.Closed), want) {
		t.Errorf("closed %v, summary says %v; want %v", *closed, ids(sum.Closed), want)
	}
	if len(sum.Opened) != 0 {
		t.Errorf("no tab should stay open, got %v", ids(sum.Opened))
	}
}

func TestDoneKeepTabsKeepsThemAll(t *testing.T) {
	s, closed := tabServer(t)
	tk := s.taskFor("a")
	tk.noteOpened("t1", false)
	tk.noteOpened("t2", false)
	sum := finishTask(t, s, "a", tabsClose, true)
	if len(*closed) != 0 {
		t.Errorf("keep_tabs closed %v", *closed)
	}
	if want := []target.ID{"t1", "t2"}; !slices.Equal(ids(sum.Opened), want) {
		t.Errorf("open tabs %v, want %v", ids(sum.Opened), want)
	}
}

func TestOpenKeepKeepsThatTab(t *testing.T) {
	s, closed := tabServer(t)
	tk := s.taskFor("a")
	tk.noteOpened("t1", false)
	tk.noteOpened("t2", true)
	sum := finishTask(t, s, "a", tabsClose, false)
	if want := []target.ID{"t1"}; !slices.Equal(*closed, want) {
		t.Errorf("closed %v, want %v", *closed, want)
	}
	if want := []target.ID{"t2"}; !slices.Equal(ids(sum.Opened), want) {
		t.Errorf("open tabs %v, want %v", ids(sum.Opened), want)
	}
}

// Only an explicit close closes tabs: the default and a request without the
// setting leave them open.
func TestDoneKeepsTabsUnlessTheSettingIsClose(t *testing.T) {
	for _, tabs := range []string{tabsKeep, Config{}.Choice("tabs"), ""} {
		s, closed := tabServer(t)
		s.taskFor("a").noteOpened("t1", false)
		sum := finishTask(t, s, "a", tabs, false)
		if len(*closed) != 0 || !slices.Equal(ids(sum.Opened), []target.ID{"t1"}) {
			t.Errorf("tabs %q: closed %v, open %v", tabs, *closed, ids(sum.Opened))
		}
	}
}

func TestDoneNeverClosesTabsItDidNotOpen(t *testing.T) {
	s, closed := tabServer(t)
	tk := s.taskFor("a")
	// The task acted on a tab that was open before it, and opened one.
	tk.touched["before"] = true
	tk.noteOpened("t1", false)
	finishTask(t, s, "a", tabsClose, false)
	if want := []target.ID{"t1"}; !slices.Equal(*closed, want) {
		t.Errorf("closed %v, want only the tab it opened %v", *closed, want)
	}
	// Another session's tabs are not this task's.
	s.taskFor("b").noteOpened("other", false)
	s.taskFor("c").noteOpened("mine", false)
	*closed = nil
	finishTask(t, s, "c", tabsClose, false)
	if want := []target.ID{"mine"}; !slices.Equal(*closed, want) {
		t.Errorf("closed %v, want %v", *closed, want)
	}
	// Without a session, done closes nothing.
	*closed = nil
	if _, err := s.finish(map[string]string{"tabs": tabsClose}); err != nil || len(*closed) != 0 {
		t.Errorf("done without a session closed %v (%v)", *closed, err)
	}
}

func TestStartWithANewTitleKeepsTheTabs(t *testing.T) {
	s, closed := tabServer(t)
	start := func(title string) {
		t.Helper()
		if _, err := s.start(map[string]string{"session": "a", "title": title, "tabs": tabsClose}); err != nil {
			t.Fatal(err)
		}
	}
	start("Read issue")
	s.taskFor("a").noteOpened("t1", false)
	s.taskFor("a").noteOpened("kept", true)

	// The same title only changes the task's settings.
	start("Read issue")
	if s.taskFor("a").renamed {
		t.Fatal("restarting the same task renamed it")
	}

	// A new title before done closes nothing: it may be the same agent
	// rewording, with a half-filled form open, or a second agent.
	start("Post comment")
	if len(*closed) != 0 {
		t.Fatalf("renaming closed %v", *closed)
	}
	tk := s.taskFor("a")
	if tk.title != "Post comment" || !slices.Equal(tk.opened, []target.ID{"t1", "kept"}) {
		t.Errorf("the tabs should carry over, got title %q opened %v", tk.title, tk.opened)
	}

	// Nor does the next done, even for tabs opened after the rename: bx
	// can't tell whose they are. It lists them.
	tk.noteOpened("t2", false)
	sum := finishTask(t, s, "a", tabsClose, false)
	if len(*closed) != 0 {
		t.Errorf("done after a rename closed %v", *closed)
	}
	if want := []target.ID{"t1", "kept", "t2"}; !slices.Equal(ids(sum.Opened), want) {
		t.Errorf("open tabs %v, want %v", ids(sum.Opened), want)
	}

	// done ended the session: the next task closes its tabs again.
	start("Next")
	s.taskFor("a").noteOpened("t3", false)
	finishTask(t, s, "a", tabsClose, false)
	if want := []target.ID{"t3"}; !slices.Equal(*closed, want) {
		t.Errorf("closed %v, want %v", *closed, want)
	}
}

func TestRenamedTaskEndsInTheHistory(t *testing.T) {
	s, _ := tabServer(t)
	for _, title := range []string{"Read issue", "Post comment"} {
		if _, err := s.start(map[string]string{"session": "a", "title": title}); err != nil {
			t.Fatal(err)
		}
	}
	p, _ := logPath("a")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"title":"Read issue"`) || !strings.Contains(string(b), `"op":"done","target":"renamed to Post comment"`) {
		t.Errorf("no done for the renamed task in the log:\n%s", b)
	}
}

func TestWatchModeKeepsTheTabs(t *testing.T) {
	s, closed := tabServer(t)
	if _, err := s.start(map[string]string{"session": "a", "title": "Show me", "task_mode": "watch"}); err != nil {
		t.Fatal(err)
	}
	s.taskFor("a").noteOpened("t1", false)
	sum := finishTask(t, s, "a", tabsClose, false)
	if len(*closed) != 0 || !slices.Equal(ids(sum.Opened), []target.ID{"t1"}) {
		t.Errorf("watch task: closed %v, open %v", *closed, ids(sum.Opened))
	}
	// Watch as the user's setting, without start, keeps them too.
	s.taskFor("b").noteOpened("t2", false)
	res, err := s.finish(map[string]string{"session": "b", "tabs": tabsClose, "mode": "watch"})
	if err != nil || len(*closed) != 0 || !slices.Equal(ids(res.(TaskSummary).Opened), []target.ID{"t2"}) {
		t.Errorf("watch setting: closed %v (%v)", *closed, err)
	}
	// A task's own fast overrides a watch setting.
	if _, err := s.start(map[string]string{"session": "c", "title": "Quick", "task_mode": "fast"}); err != nil {
		t.Fatal(err)
	}
	s.taskFor("c").noteOpened("t3", false)
	if _, err := s.finish(map[string]string{"session": "c", "tabs": tabsClose, "mode": "watch"}); err != nil || !slices.Equal(*closed, []target.ID{"t3"}) {
		t.Errorf("fast task under a watch setting: closed %v (%v)", *closed, err)
	}
}

func TestDailyCLISessionClosesOnlyStartedTabs(t *testing.T) {
	s, closed := tabServer(t)
	const day = "cli-2026-12-08"
	// Without bx start, done closes nothing and lists the tab.
	s.taskFor(day).noteOpened("by-hand", false)
	sum := finishTask(t, s, day, tabsClose, false)
	if len(*closed) != 0 || !slices.Equal(ids(sum.Opened), []target.ID{"by-hand"}) {
		t.Errorf("no start: closed %v, open %v", *closed, ids(sum.Opened))
	}
	// A tab opened before bx start stays; one opened under it closes.
	s.taskFor(day).noteOpened("before", false)
	if _, err := s.start(map[string]string{"session": day, "title": "Check build"}); err != nil {
		t.Fatal(err)
	}
	s.taskFor(day).noteOpened("started", false)
	sum = finishTask(t, s, day, tabsClose, false)
	if !slices.Equal(*closed, []target.ID{"started"}) || !slices.Equal(ids(sum.Opened), []target.ID{"before"}) {
		t.Errorf("with start: closed %v, open %v", *closed, ids(sum.Opened))
	}
	// An agent session closes without start.
	*closed = nil
	s.taskFor("bx-0123abcd").noteOpened("t1", false)
	finishTask(t, s, "bx-0123abcd", tabsClose, false)
	if !slices.Equal(*closed, []target.ID{"t1"}) {
		t.Errorf("agent session: closed %v", *closed)
	}
}

func TestTabsSetting(t *testing.T) {
	var c Config
	if c.Choice("tabs") != tabsKeep {
		t.Errorf("default tabs = %q, want keep", c.Choice("tabs"))
	}
	if err := c.Set("tabs", "close", false); err != nil || c.Choice("tabs") != tabsClose {
		t.Errorf("set tabs close: %v, got %q", err, c.Choice("tabs"))
	}
	if err := c.Set("tabs", "sometimes", false); err == nil {
		t.Error("tabs took an unknown value")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BX_TABS", "close")
	if got := howToWork()["tabs"]; got != tabsClose {
		t.Errorf("BX_TABS=close: howToWork tabs = %q", got)
	}
}
