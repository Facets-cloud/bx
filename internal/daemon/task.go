package daemon

import (
	"sync"
	"time"

	"github.com/chromedp/cdproto/target"
)

// task is one agent's piece of browser work: a session that opens with the
// agent's first command (or its start call) and closes when it calls done.
// It holds what the agent chose for the task and what it did, across tabs
// and profiles.
type task struct {
	id      string
	mu      sync.Mutex
	title   string
	mode    string // "fast" or "watch"; empty means the request's own
	pace    string // "full" or "human"; empty means the request's own
	typing  string // "paste" or "keys"; empty means the request's own
	started time.Time
	actions int
	opened  []target.ID        // tabs the task opened, in order
	keep    map[target.ID]bool // opened tabs to leave open when the task ends (open with keep)
	touched map[target.ID]bool // tabs the task acted on
}

// TaskSummary is what done returns: what the session did, the tabs it
// opened that stay open, and the ones done closed.
type TaskSummary struct {
	Title   string  `json:"title,omitempty"`
	Seconds float64 `json:"seconds"`
	Actions int     `json:"actions"`
	Opened  []Tab   `json:"opened_tabs"`           // tabs the task opened that stay open
	Closed  []Tab   `json:"closed_tabs,omitempty"` // tabs the task opened that done closed
	Log     string  `json:"log,omitempty"`         // the session's audit log file
}

// The tabs setting: what happens to the tabs a task opened when it ends.
const (
	tabsClose = "close" // close them, except the ones kept (the default)
	tabsKeep  = "keep"  // leave them all open, as bx did before
)

// TODO: also keep a tab the user worked in or brought to the front during
// the task. bx can't tell that cheaply yet: its own input events look like
// the user's, and in watch mode bx brings tabs to the front itself.

// taskFor returns the session a request belongs to, starting it on first
// use. Requests without a session id have none.
func (s *server) taskFor(id string) *task {
	if id == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.tasks[id]
	if t == nil {
		t = newTask(id)
		s.tasks[id] = t
	}
	return t
}

func newTask(id string) *task {
	return &task{id: id, started: time.Now(), keep: map[target.ID]bool{}, touched: map[target.ID]bool{}}
}

// taskTitle is the title a session started with, if any.
func (s *server) taskTitle(id string) string {
	s.mu.Lock()
	t := s.tasks[id]
	s.mu.Unlock()
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.title
}

// start names the session and sets its mode, pace and typing; they override
// what each request carries for the rest of the session. Called again with
// the same title it only changes them. Called with a new title after a
// titled task that never called done, it ends that task first: the agent
// abandoned it, so its tabs close as done would close them.
func (s *server) start(a map[string]string) (any, error) {
	t := s.taskFor(a["session"])
	if t == nil {
		return nil, nil
	}
	t.mu.Lock()
	abandoned := t.title != "" && a["title"] != "" && a["title"] != t.title
	t.mu.Unlock()
	if abandoned {
		s.mu.Lock()
		if s.tasks[t.id] == t {
			delete(s.tasks, t.id)
		}
		s.mu.Unlock()
		closing, _ := t.endTabs(a["tabs"], false)
		s.closeTabs(closing)
		t = s.taskFor(a["session"])
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.title, t.mode, t.pace, t.typing = a["title"], a["task_mode"], a["task_pace"], a["task_typing"]
	return map[string]string{"session": t.id, "title": t.title}, nil
}

// apply sets a tab's pointer and pacing for a request: the session's
// choices when it made them, else the request's. A session's request also
// marks the tab as taken over, until done.
func (t *task) apply(sess *tabSession, a map[string]string) {
	pace, typing := a["pace"], a["typing"]
	if t != nil {
		t.mu.Lock()
		if t.pace != "" {
			pace = t.pace
		}
		if t.typing != "" {
			typing = t.typing
		}
		t.touched[sess.id] = true
		t.actions++
		sess.title.Store(t.title)
		t.mu.Unlock()
		sess.markTakeover()
	} else {
		sess.title.Store("")
	}
	sess.fast.Store(pace != "human")
	sess.keyTyping.Store(typing == "keys")
}

// noteOpened records a tab the session opened; with keep, it stays open
// when the task ends.
func (t *task) noteOpened(id target.ID, keep bool) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.opened = append(t.opened, id)
	if keep {
		t.keep[id] = true
	}
	t.mu.Unlock()
}

// endTabs splits the tabs the task opened into those to close and those to
// leave open as the task ends. tabs is the tabs setting; keepAll is done's
// keep_tabs. Only tabs the task opened are ever closed: a tab that was open
// before the task is not in t.opened.
func (t *task) endTabs(tabs string, keepAll bool) (closing, keeping []target.ID) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, id := range t.opened {
		if keepAll || tabs == tabsKeep || t.keep[id] {
			keeping = append(keeping, id)
		} else {
			closing = append(closing, id)
		}
	}
	return closing, keeping
}

// closeTabs closes tabs a task opened, best effort: one the agent or the
// user already closed is skipped. It returns the ones it closed.
func (s *server) closeTabs(ids []target.ID) []Tab {
	closed := []Tab{}
	for _, tab := range s.tabsByID(ids) {
		id := target.ID(tab.ID)
		if s.closeFn != nil {
			if s.closeFn(id) == nil {
				closed = append(closed, tab)
			}
			continue
		}
		s.dropSession(id)
		if s.closeTarget(id) == nil {
			closed = append(closed, tab)
		}
	}
	return closed
}

// tabsByID describes the tabs that are still open among ids, in order.
func (s *server) tabsByID(ids []target.ID) []Tab {
	tabs := []Tab{}
	if len(ids) == 0 {
		return tabs
	}
	if s.closeFn != nil { // a test, without a browser
		for _, id := range ids {
			tabs = append(tabs, Tab{ID: string(id)})
		}
		return tabs
	}
	names := s.profileNames()
	for _, id := range ids {
		if info, err := s.findTab(string(id)); err == nil {
			tabs = append(tabs, s.tabInfo(info, names))
		}
	}
	return tabs
}

// finish closes the session: its tabs' pointers show Done and the summary,
// then go away, and the tabs it opened close unless they are kept (keepAll,
// open's keep, or the tabs setting keep). Without a session it tidies every
// tab bx has drawn on and closes nothing.
func (s *server) finish(id, summary, tabs string, keepAll bool) (any, error) {
	s.mu.Lock()
	t := s.tasks[id]
	delete(s.tasks, id)
	s.mu.Unlock()
	if t == nil {
		return s.done(summary, nil)
	}
	t.mu.Lock()
	touched := t.touched
	sum := TaskSummary{Title: t.title, Seconds: time.Since(t.started).Seconds(), Actions: t.actions}
	t.mu.Unlock()
	if _, err := s.done(summary, touched); err != nil {
		return nil, err
	}
	sum.Log, _ = logPath(id)
	closing, keeping := t.endTabs(tabs, keepAll)
	sum.Closed = s.closeTabs(closing)
	sum.Opened = s.tabsByID(keeping)
	return sum, nil
}
