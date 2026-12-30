package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/chromedp/cdproto/accessibility"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/target"
)

// fakePage is a page that changes at set times after the action.
type fakePage struct {
	change  time.Duration // when its content changes; 0 is at once, negative never
	seen    bool          // the change is one the watcher counts as the effect
	pending bool          // a link or a form is on its way
	start   time.Duration // when a load starts; 0 is never
	stop    time.Duration // when it ends
}

func TestSettle(t *testing.T) {
	const ms = time.Millisecond
	cases := []struct {
		name    string
		page    fakePage
		patient bool
		lo, hi  time.Duration
	}{
		{"an instant effect is answered at once", fakePage{seen: true}, false, 50 * ms, 70 * ms},
		{"nothing changes: as long as before", fakePage{change: -1}, false, 200 * ms, 220 * ms},
		{"an effect at 130ms is still in the reply", fakePage{change: 130 * ms, seen: true}, false, 180 * ms, 200 * ms},
		{"an effect at 190ms is still in the reply", fakePage{change: 190 * ms, seen: true}, false, 240 * ms, 260 * ms},
		{"a class change is not the effect", fakePage{}, false, 200 * ms, 220 * ms},
		{"a batch step waits in full", fakePage{seen: true}, true, 200 * ms, 220 * ms},
		{"a link waits for its page", fakePage{seen: true, pending: true, start: 80 * ms, stop: 600 * ms}, false, 700 * ms, 720 * ms},
		{"a link that goes nowhere", fakePage{seen: true, pending: true}, false, 200 * ms, 220 * ms},
		{"a load that never ends", fakePage{change: -1, start: 10 * ms, stop: time.Hour}, false, 3 * time.Second, 3200 * ms},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				began, l := time.Now(), &loads{}
				settle(t.Context(), began, c.patient, func() (pageState, error) {
					at, last := time.Since(began), time.Duration(0)
					if c.page.change >= 0 && at >= c.page.change {
						last = c.page.change
					}
					loading := c.page.start > 0 && at >= c.page.start
					if loading {
						l.started.Store(1)
						if at < c.page.stop {
							return pageState{}, errors.New("the document is being replaced")
						}
						l.stopped.Store(1)
						last = c.page.stop
					}
					changed := c.page.change >= 0 && at >= c.page.change
					return pageState{Seen: c.page.seen && changed && !loading, Pending: c.page.pending,
						Quiet: float64((at - last) / ms), Ready: true}, nil
				}, l)
				if took := time.Since(began); took < c.lo || took > c.hi {
					t.Errorf("took %s, want %s to %s", took, c.lo, c.hi)
				}
			})
		})
	}
}

func TestSettleEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		began := time.Now()
		settle(t.Context(), began, false, func() (pageState, error) { return pageState{Ready: true}, nil }, &loads{}) // never quiet
		if took := time.Since(began); took < maxWait || took > maxWait+pollEvery {
			t.Errorf("a page that never goes quiet took %s", took)
		}
		ctx, cancel := context.WithCancel(t.Context()) // a dialog opened
		cancel()
		began = time.Now()
		settle(ctx, began, false, func() (pageState, error) { return pageState{}, ctx.Err() }, &loads{})
		if time.Since(began) != 0 {
			t.Error("kept waiting after the action was interrupted")
		}
	})
}

// "Loading..." shows at once and the next step at 130ms. The reply goes out on
// the first; a request right after it waits for the second, as long as the
// action would have waited in full, and one that comes later doesn't wait.
func TestNextRequestFinishesTheWait(t *testing.T) {
	const ms = time.Millisecond
	for _, c := range []struct {
		name         string
		think        time.Duration
		loads        bool // the next step is a new page, loaded at 600ms
		lo, hi, owes time.Duration
	}{
		{"right after", 0, false, 230 * ms, 250 * ms, 200 * ms},
		{"later", time.Second, false, time.Second, 1100 * ms, 0},
		{"a load that starts at 130ms", 0, true, 700 * ms, 720 * ms, 700 * ms},
	} {
		synctest.Test(t, func(t *testing.T) {
			began, l, sess := time.Now(), &loads{}, &tabSession{}
			page := func() (pageState, error) {
				at, last := time.Since(began), time.Duration(0)
				if at >= 130*ms {
					last = 130 * ms
					if c.loads {
						l.started.Store(1)
						if at < 600*ms {
							return pageState{}, errors.New("the document is being replaced")
						}
						l.stopped.Store(1)
						last = 600 * ms
					}
				}
				return pageState{Seen: true, Quiet: float64((at - last) / ms), Ready: true}, nil
			}
			if !settle(t.Context(), began, false, page, l) || time.Since(began) > 70*ms {
				t.Fatalf("%s: no early reply, after %s", c.name, time.Since(began))
			}
			sess.finishLater(func() { settle(t.Context(), began, true, page, l) })
			time.Sleep(c.think)
			asked := time.Now()
			s := &server{sessions: map[target.ID]*tabSession{"T": sess}}
			s.waitOut("T")
			if at := time.Since(began); at < c.lo || at > c.hi {
				t.Errorf("%s: went on at %s, want %s to %s", c.name, at, c.lo, c.hi)
			}
			if waited := time.Since(asked); waited > c.owes {
				t.Errorf("%s: waited %s, want at most %s", c.name, waited, c.owes)
			}
			s.waitOut("other") // a tab bx isn't on
		})
	}
}

// A read says once that the page changed, and leaves the list to the next
// action, snapshot or wait. A new page is listed at once.
func TestLateHow(t *testing.T) {
	for _, c := range []struct {
		op, state    string
		went, hinted bool
		list, hint   bool
	}{
		{"eval", "changed", false, false, false, true},
		{"eval", "changed", false, true, false, false},
		{"eval", "changed", true, false, false, true},
		{"eval", "new", true, true, true, false},
		{"eval", "", false, false, false, false},
		{"screenshot", "changed", false, false, false, true},
		{"click", "changed", false, true, true, false},
		{"snapshot", "changed", false, true, true, false},
		{"wait", "changed", false, false, true, false},
		{"click", "", true, false, true, false},
		{"click", "", false, false, false, false},
	} {
		if list, hint := lateHow(c.op, c.state, c.went, c.hinted); list != c.list || hint != c.hint {
			t.Errorf("%+v: got list %v, hint %v", c, list, hint)
		}
	}
}

func TestCapped(t *testing.T) {
	lines := slices.Repeat([]string{"+ e1 button"}, maxChanges)
	if got := capped(lines); !slices.Equal(got, lines) {
		t.Errorf("%d lines became %d", len(lines), len(got))
	}
	long := append(slices.Clone(lines), "x", "y", "z")
	got := capped(long)
	if len(got) != maxChanges+1 || got[maxChanges] != "… 3 more lines left out: take a snapshot to see the whole page" || long[maxChanges] != "x" {
		t.Errorf("got %d lines ending %q; the input now has %q", len(got), got[len(got)-1], long[maxChanges])
	}
}

func TestMoved(t *testing.T) {
	was := place{"https://x/a", "A"}
	if got := moved(was, was); got != nil {
		t.Errorf("same place: %v", got)
	}
	want := []string{"url is now https://x/b", `title is now "B"`}
	if got := moved(was, place{"https://x/b", "B"}); !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// After a late navigation refs go on from the old page's, so a ref the
// agent still holds can't name an element of the new page.
func TestRefsGoOnAfterLateNavigation(t *testing.T) {
	_, old := buildSnapshot(oneButton("Delete", 10), refState{})
	nodes, now := buildSnapshot(oneButton("Buy", 20), refState{next: old.next})
	if nodes[0].Ref != "e2" {
		t.Errorf("new page's button is %s, want e2", nodes[0].Ref)
	}
	if _, ok := now.refs["e1"]; ok {
		t.Error("e1 still names something")
	}
}

// A ref to an element a late change hid still names it, and only it.
func TestRefsOfHiddenElementsStayAfterLateChange(t *testing.T) {
	_, old := buildSnapshot(oneButton("Spinner", 10), refState{})
	old.in["e1"], old.shows["e1"] = docKey{target: "F"}, docKey{target: "G"}
	nodes, now := buildSnapshot(oneButton("Save", 20), old)
	now.keep(old)
	if nodes[0].Ref != "e2" || now.refs["e2"] != 20 || now.refs["e1"] != 10 {
		t.Errorf("Save is %s, refs %v", nodes[0].Ref, now.refs)
	}
	if now.in["e1"].target != "F" || now.shows["e1"].target != "G" {
		t.Errorf("e1 lost its frame: in %v, shows %v", now.in, now.shows)
	}
	now.keep(refState{refs: map[string]cdp.BackendNodeID{"e2": 99}})
	if now.refs["e2"] != 20 {
		t.Error("an old ref replaced a current one")
	}
}

func oneButton(name string, id cdp.BackendNodeID) []*accessibility.Node {
	return []*accessibility.Node{
		{NodeID: "1", Role: axv("RootWebArea"), ChildIDs: []accessibility.NodeID{"2"}},
		{NodeID: "2", ParentID: "1", Role: axv("button"), Name: axv(name), BackendDOMNodeID: id},
	}
}

func TestMissing(t *testing.T) {
	if got := missing([]string{"a", "b", "c"}, []string{"b", "gone"}); !slices.Equal(got, []string{"a", "c"}) {
		t.Errorf("got %v", got)
	}
	if got := missing([]string{"a"}, []string{"a"}); got == nil || len(got) != 0 {
		t.Errorf("want an empty list, not null, got %#v", got)
	}
}

// The daemon takes late changes off the next action's only for a client that
// says it reads them: an older one sends no such field.
func TestReadsLateOnTheWire(t *testing.T) {
	var old, now Request
	if err := json.Unmarshal([]byte(`{"op":"eval","args":{"tab":"T"}}`), &old); err != nil || old.ReadsLate {
		t.Errorf("an older client's request reads late: %v %v", old.ReadsLate, err)
	}
	b, err := json.Marshal(Request{Op: "eval", Late: func([]string) {}, ReadsLate: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &now); err != nil || !now.ReadsLate {
		t.Errorf("lost on the wire: %s %v", b, err)
	}
}
