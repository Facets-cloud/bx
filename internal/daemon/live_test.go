package daemon

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"slices"
	"testing"
)

// TestLiveTaskTabs runs open, done and start against a real browser, so
// closeTabs, dropSession, closeTarget and tabsByID run for real. It needs a
// bx daemon from this build already running for the browser named by
// BX_LIVE_BROWSER, such as chrome-agent after bx launch and bx list tabs
// --browser chrome-agent; BX_LIVE_PROFILE picks the profile. It only acts
// on tabs it opens.
func TestLiveTaskTabs(t *testing.T) {
	b := os.Getenv("BX_LIVE_BROWSER")
	if b == "" {
		t.Skip("set BX_LIVE_BROWSER to run against a real browser")
	}
	t.Setenv("BX_MODE", "fast")
	t.Setenv("BX_TABS", "close")
	profile := os.Getenv("BX_LIVE_PROFILE")
	var st Status
	if err := Call(b, Request{Op: "status"}, &st, false); err != nil {
		t.Fatal(err)
	}
	if st.Version != Version {
		t.Fatalf("the running daemon is bx %s, not this build (%s): stop it first", st.Version, Version)
	}

	r := make([]byte, 4)
	_, _ = rand.Read(r)
	session := "bx-live-" + hex.EncodeToString(r)
	call := func(op string, args map[string]string, out any) {
		t.Helper()
		args["session"] = session
		if err := Call(b, Request{Op: op, Args: args}, out, false); err != nil {
			t.Fatalf("%s %v: %v", op, args, err)
		}
	}
	open := func(name string, keep bool) string {
		t.Helper()
		var tab Tab
		call("open", map[string]string{"url": "about:blank#" + name, "profile": profile, "keep": map[bool]string{true: "true"}[keep]}, &tab)
		t.Logf("open %s%s -> %s", name, map[bool]string{true: " --keep"}[keep], tab.ID)
		return tab.ID
	}
	done := func(keepTabs bool) TaskSummary {
		t.Helper()
		var sum TaskSummary
		call("done", map[string]string{"summary": "live test", "keep_tabs": map[bool]string{true: "true"}[keepTabs]}, &sum)
		t.Logf("done%s -> closed %v, opened %v", map[bool]string{true: " --keep-tabs"}[keepTabs], tabIDs(sum.Closed), tabIDs(sum.Opened))
		return sum
	}
	isOpen := func(id string) bool {
		t.Helper()
		var tabs []Tab
		call("tabs", map[string]string{}, &tabs)
		return slices.ContainsFunc(tabs, func(tab Tab) bool { return tab.ID == id })
	}
	closeTab := func(id string) {
		t.Helper()
		call("close", map[string]string{"tab": id}, nil)
	}

	// open, open --keep, a tab closed by hand, then done.
	call("start", map[string]string{"title": "Live: done closes"}, nil)
	plain, kept, byHand := open("plain", false), open("kept", true), open("by-hand", false)
	closeTab(byHand)
	sum := done(false)
	if !slices.Equal(tabIDs(sum.Closed), []string{plain}) || !slices.Equal(tabIDs(sum.Opened), []string{kept}) {
		t.Errorf("done: closed %v, opened %v; want closed [%s], opened [%s]", tabIDs(sum.Closed), tabIDs(sum.Opened), plain, kept)
	}
	if isOpen(plain) || !isOpen(kept) || isOpen(byHand) {
		t.Errorf("after done: plain open %v, kept open %v, by-hand open %v", isOpen(plain), isOpen(kept), isOpen(byHand))
	}
	closeTab(kept)

	// done --keep-tabs.
	call("start", map[string]string{"title": "Live: keep tabs"}, nil)
	a := open("keep-tabs", false)
	sum = done(true)
	if len(sum.Closed) != 0 || !slices.Equal(tabIDs(sum.Opened), []string{a}) || !isOpen(a) {
		t.Errorf("done --keep-tabs: closed %v, opened %v", tabIDs(sum.Closed), tabIDs(sum.Opened))
	}
	closeTab(a)

	// A reworded start closes nothing, then or at done.
	call("start", map[string]string{"title": "Live: fill form"}, nil)
	form := open("form", false)
	call("start", map[string]string{"title": "Live: fill the form"}, nil)
	if !isOpen(form) {
		t.Fatal("a reworded start closed the task's tab")
	}
	later := open("later", false)
	sum = done(false)
	if len(sum.Closed) != 0 || !slices.Equal(tabIDs(sum.Opened), []string{form, later}) || !isOpen(form) || !isOpen(later) {
		t.Errorf("done after a reworded start: closed %v, opened %v", tabIDs(sum.Closed), tabIDs(sum.Opened))
	}
	closeTab(form)
	closeTab(later)
}

func tabIDs(tabs []Tab) []string {
	out := []string{}
	for _, t := range tabs {
		out = append(out, t.ID)
	}
	return out
}
