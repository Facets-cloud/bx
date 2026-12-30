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
				settle(t.Context(), c.patient, func() (pageState, error) {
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
		settle(t.Context(), false, func() (pageState, error) { return pageState{Ready: true}, nil }, &loads{}) // never quiet
		if took := time.Since(began); took < maxWait || took > maxWait+pollEvery {
			t.Errorf("a page that never goes quiet took %s", took)
		}
		ctx, cancel := context.WithCancel(t.Context()) // a dialog opened
		cancel()
		began = time.Now()
		settle(ctx, false, func() (pageState, error) { return pageState{}, ctx.Err() }, &loads{})
		if time.Since(began) != 0 {
			t.Error("kept waiting after the action was interrupted")
		}
	})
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
