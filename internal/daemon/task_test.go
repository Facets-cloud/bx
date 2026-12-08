package daemon

import (
	"slices"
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
	res, err := s.finish(session, "did it", tabs, keepAll)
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

func TestTabsSettingKeepKeepsThemAll(t *testing.T) {
	s, closed := tabServer(t)
	s.taskFor("a").noteOpened("t1", false)
	sum := finishTask(t, s, "a", tabsKeep, false)
	if len(*closed) != 0 || !slices.Equal(ids(sum.Opened), []target.ID{"t1"}) {
		t.Errorf("tabs keep: closed %v, open %v", *closed, ids(sum.Opened))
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
	if _, err := s.finish("", "", tabsClose, false); err != nil || len(*closed) != 0 {
		t.Errorf("done without a session closed %v (%v)", *closed, err)
	}
}

func TestStartWithANewTitleEndsTheAbandonedTask(t *testing.T) {
	s, closed := tabServer(t)
	start := func(title, tabs string) {
		t.Helper()
		if _, err := s.start(map[string]string{"session": "a", "title": title, "tabs": tabs}); err != nil {
			t.Fatal(err)
		}
	}
	start("Read issue", tabsClose)
	s.taskFor("a").noteOpened("t1", false)
	s.taskFor("a").noteOpened("kept", true)

	// The same title only changes the task's settings.
	start("Read issue", tabsClose)
	if len(*closed) != 0 {
		t.Fatalf("restarting the same task closed %v", *closed)
	}

	// A new title without done: the old task was abandoned.
	start("Post comment", tabsClose)
	if want := []target.ID{"t1"}; !slices.Equal(*closed, want) {
		t.Errorf("closed %v, want %v", *closed, want)
	}
	tk := s.taskFor("a")
	if tk.title != "Post comment" || len(tk.opened) != 0 || tk.actions != 0 {
		t.Errorf("the new task should start afresh, got title %q opened %v actions %d", tk.title, tk.opened, tk.actions)
	}

	// With the tabs setting keep, an abandoned task's tabs stay open too.
	tk.noteOpened("t2", false)
	*closed = nil
	start("Third", tabsKeep)
	if len(*closed) != 0 {
		t.Errorf("tabs keep: abandoning closed %v", *closed)
	}
}

func TestTabsSetting(t *testing.T) {
	var c Config
	if c.Choice("tabs") != tabsClose {
		t.Errorf("default tabs = %q, want close", c.Choice("tabs"))
	}
	if err := c.Set("tabs", "keep", false); err != nil || c.Choice("tabs") != tabsKeep {
		t.Errorf("set tabs keep: %v, got %q", err, c.Choice("tabs"))
	}
	if err := c.Set("tabs", "sometimes", false); err == nil {
		t.Error("tabs took an unknown value")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BX_TABS", "keep")
	if got := howToWork()["tabs"]; got != tabsKeep {
		t.Errorf("BX_TABS=keep: howToWork tabs = %q", got)
	}
}
