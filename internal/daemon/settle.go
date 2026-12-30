package daemon

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
)

const (
	pollEvery = 15 * time.Millisecond
	seenQuiet = 50 * time.Millisecond  // reply once the effect is seen and nothing changed for this long
	minWait   = 200 * time.Millisecond // without a seen effect, wait at least this long
	fullQuiet = 100 * time.Millisecond // and until nothing changed for this long
	maxWait   = 3 * time.Second        // for a page to load, and again for it to go quiet
)

// pageState is what the watcher in the page (see watchJS) knows about the
// running action.
type pageState struct {
	Seen    bool    `json:"seen"`    // the action's input arrived, and the page showed something new after it
	Pending bool    `json:"pending"` // it is about to leave the page: a link, a form or a script's navigation
	Quiet   float64 `json:"quiet"`   // ms since the page last changed
	Ready   bool    `json:"ready"`   // the document has finished loading
}

// settle returns when the action's effect is on the page: soon after it is
// seen or, when nothing shows, after minWait and once the page is quiet. A
// navigation is waited for until it has loaded. With patient it never takes
// the short way: a batch step must not start before the last one's effect,
// and what comes first may be only a "Saving...". start is when the action
// ended. It reports whether it took the short way, so the caller can have
// the rest of the wait done before the next request (see finishLater).
func settle(ctx context.Context, start time.Time, patient bool, read func() (pageState, error), l *loads) bool {
	loaded := start // when the page last stopped loading
	for ; ctx.Err() == nil; time.Sleep(pollEvery) {
		st, err := read()
		now := time.Now()
		if l.started.Load() > 0 && (err != nil || !st.Ready || l.started.Load() > l.stopped.Load()) {
			if now.Sub(start) >= maxWait {
				return false // still loading: late reports the rest
			}
			loaded = now
			continue
		}
		quiet := time.Duration(st.Quiet * float64(time.Millisecond))
		switch {
		case now.Sub(loaded) >= maxWait:
			return false
		case err != nil: // the document is being replaced
		case !patient && l.started.Load() == 0 && st.Seen && !st.Pending && quiet >= seenQuiet:
			return true
		case now.Sub(start) >= minWait && now.Sub(loaded) >= fullQuiet && quiet >= fullQuiet:
			return false
		}
	}
	return false
}

// finishLater runs the rest of a wait that a reply cut short. The reply goes
// out meanwhile; the next request on the tab waits for it to end (see
// waitOut), so a second click can't land on a page still showing
// "Loading...". A request that comes after it ended pays nothing.
func (sess *tabSession) finishLater(wait func()) {
	done := make(chan struct{})
	sess.dmu.Lock()
	sess.rest = done
	sess.dmu.Unlock()
	go func() {
		defer close(done)
		wait()
	}()
}

// waitOut waits until the last action has had its full wait.
func (sess *tabSession) waitOut() {
	sess.dmu.Lock()
	rest := sess.rest
	sess.dmu.Unlock()
	if rest != nil {
		<-rest
	}
}

// waitOut is the session's waitOut for tab id, if bx is attached to it.
func (s *server) waitOut(id string) {
	s.mu.Lock()
	sess := s.sessions[target.ID(id)]
	s.mu.Unlock()
	if sess != nil {
		sess.waitOut()
	}
}

// loads counts the main frame's loads that started and ended during an action.
type loads struct{ started, stopped atomic.Int32 }

func (sess *tabSession) countLoads(ctx context.Context, main cdp.FrameID) *loads {
	l := &loads{}
	// Subscribed here, not in the goroutines, so no load is missed.
	started, stopped := cdp.Events(ctx, sess.t, page.FrameStartedLoading), cdp.Events(ctx, sess.t, page.FrameStoppedLoading)
	go func() {
		for ev, err := range started {
			if err != nil {
				return
			}
			if ev.FrameID == main {
				l.started.Add(1)
			}
		}
	}()
	go func() {
		for ev, err := range stopped {
			if err != nil {
				return
			}
			if ev.FrameID == main {
				l.stopped.Add(1)
			}
		}
	}()
	return l
}

func (sess *tabSession) pageState(ctx context.Context) (pageState, error) {
	return chromedp.Run(ctx, chromedp.Evaluate[pageState](watchJS+".state()"))
}

// watchJS is the page's watcher, made on first use. It records two things:
//
//   - for the running action, whether its effect shows yet. Only a change
//     after the action's own input event counts, and only one a person
//     would notice: text or a control that comes or goes, or a control's
//     value or state. A class or style change, a disabled button or an empty
//     element (a ripple, a spinner) often comes before the real effect, so
//     those only restart the quiet time;
//   - between replies, whether anything changed (dirty): "changed", or "new"
//     for a document no snapshot was taken of. It stops observing at the
//     first change after the action's full wait (calm, with the times settle
//     uses), so a page bx has left alone pays nothing more.
//
// bx's own elements, and the head, where bx marks the title and the icon,
// don't count; late compares the title itself.
const watchJS = `(() => {
	const K = Symbol.for("bx.watch");
	if (window[K]) return window[K];
	const w = window[K] = {dirty: "new"};
	let acting = false, input = false, seen = false, leaving = null, going = false, last = performance.now();
	let from = 0, polled = false, calm = true; // when the action ended, and whether the page went quiet after it
	const OWN = /^(BX-|SCRIPT$)/, CONTROL = "input,button,select,textarea,img,canvas,video,iframe";
	const STATE = /^(hidden|open|value|checked|selected|aria-(expanded|checked|selected|pressed|invalid|current|valuenow|label))$/;
	const shows = n => n.nodeType === 3 ? n.data.trim() !== "" :
		n.nodeType === 1 && !/^(STYLE|LINK|META|TEMPLATE|NOSCRIPT)$/.test(n.nodeName) &&
		(n.textContent.trim() !== "" || n.matches(CONTROL) || !!n.querySelector(CONTROL));
	const note = (records, main) => {
		const now = performance.now();
		if ((now >= from + 200 && now - last >= 100) || now >= from + 3000) calm = true;
		for (const r of records) {
			const t = r.target.nodeType === 1 ? r.target : r.target.parentElement;
			const nodes = [...r.addedNodes, ...r.removedNodes];
			if (t && (OWN.test(t.nodeName) || t.closest("head"))) continue;
			if (r.type === "childList" && nodes.every(n => OWN.test(n.nodeName))) continue;
			w.dirty = w.dirty || "changed";
			if (main) last = now;
			if (input && !seen && (!t || t.checkVisibility()) && (r.type === "characterData" ||
				(r.type === "attributes" ? STATE.test(r.attributeName) : nodes.some(shows)))) {
				seen = true;
				last = now;
			}
		}
		if (w.dirty && !acting && calm) for (const o of [top, deep]) o.disconnect();
	};
	const top = new MutationObserver(r => note(r, true)), deep = new MutationObserver(r => note(r, false));
	const observe = () => {
		const what = {subtree: true, childList: true, attributes: true, characterData: true};
		top.observe(document, what);
		const inside = root => {
			for (const n of root.querySelectorAll("*")) {
				let d = n.shadowRoot;
				if (n.nodeName === "IFRAME") try { d = n.contentDocument; } catch (e) {}
				if (d) { deep.observe(d, what); inside(d); }
			}
		};
		inside(document);
	};
	// What changed before the action's last input event is not its effect.
	const on = e => {
		if (!acting || (e.type === "keydown" && e.key.length === 1 && !e.ctrlKey && !e.metaKey)) return;
		note(top.takeRecords(), true);
		note(deep.takeRecords(), false);
		input = true;
		seen = e.type === "input"; // the field shows its new value
		if (seen) { w.dirty = w.dirty || "changed"; last = performance.now(); }
		if (e.type === "submit" || (e.type === "click" && e.composedPath().some(n => n.matches && n.matches("a[href], area[href]")))) leaving = e;
	};
	for (const t of ["click", "input", "keydown", "submit"]) addEventListener(t, on, {capture: true, passive: true});
	if (window.navigation) navigation.addEventListener("navigate", e => {
		leaving = null;
		if (!e.destination.sameDocument) going = true;
	});
	addEventListener("pagehide", () => { w.dirty = "new"; }); // going back can bring this document back
	w.act = () => { acting = true; input = seen = going = polled = calm = false; leaving = null; from = performance.now(); observe(); };
	w.arm = () => { acting = w.dirty = false; observe(); };
	w.state = () => {
		if (!polled) { polled = true; from = performance.now(); } // settle has just begun
		return {seen, pending: going || (!!leaving && !leaving.defaultPrevented),
			quiet: performance.now() - last, ready: document.readyState === "complete"};
	};
	return w;
})()`
