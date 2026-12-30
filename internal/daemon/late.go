package daemon

import (
	"context"
	"fmt"
	"time"

	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
)

// place is the page a tab is on, as a reply gave it.
type place struct{ url, title string }

// peekJS reads the page's place, and whether anything changed on it since
// the last snapshot. A page without the watcher is a new one.
const peekJS = `[location.href, document.title, (w => w ? w.dirty || "" : "new")(window[Symbol.for("bx.watch")])]`

// listOps get the full list of late changes. The other ops only read, or
// change nothing on the page: a snapshot for each would make an eval on a
// page that never rests slow, and its reply long.
var listOps = map[string]bool{
	"click": true, "hover": true, "drag": true, "fill": true, "type": true, "batch": true, "key": true,
	"upload": true, "download": true, "mouse": true, "goto": true, "snapshot": true, "wait": true,
}

const changedLine = "the page changed: the next action or snapshot lists how"

// lateHow says how a reply to op reports a late change: state is what the
// watcher says ("", "changed" or "new"), went that the URL changed, hinted
// that a read said so since the last snapshot. A new page is always listed,
// since the refs the agent has are gone.
func lateHow(op, state string, went, hinted bool) (list, hint bool) {
	if listOps[op] || state == "new" {
		return state != "" || went, false
	}
	return false, state != "" && !hinted
}

// late reports what the page did after the tab's last reply: tabs it opened,
// a new place, and the same change lines an action reports, or for a read one
// line saying the page changed, with the list still owed. It runs before
// the request, so the request's own changes stay apart from these; for a wait
// it runs after, as what the wait reports. A page where nothing changed costs
// one small script call and a list of the tabs.
// A tab that is busy or shows a dialog is left for the next request.
func (s *server) late(tab, op string) []string {
	s.mu.Lock()
	sess := s.sessions[target.ID(tab)]
	s.mu.Unlock()
	if sess == nil || sess.ctx.Err() != nil || !sess.mu.TryLock() {
		return nil
	}
	defer sess.mu.Unlock()
	if sess.pendingDialog() != nil || sess.told == (place{}) {
		return nil
	}
	ctx, cancel := context.WithTimeout(sess.ctx, 5*time.Second)
	defer cancel()
	v, err := chromedp.Run(ctx, chromedp.Evaluate[[]string](peekJS))
	if err != nil || len(v) != 3 {
		return nil
	}
	now := place{v[0], stripTakeover(v[1])}
	var tabs []string
	for _, id := range s.newTabs(sess) {
		tabs = append(tabs, "opened new tab "+id)
	}
	out := append(tabs, moved(sess.told, now)...)
	list, hint := lateHow(op, v[2], now.url != sess.told.url, sess.hinted)
	if sess.snap != nil && hint {
		out, sess.hinted = append(out, changedLine), true
	}
	if sess.snap != nil && list {
		loader := sess.loaderID(ctx)
		if loader == "" {
			return tabs
		}
		old, refs, fresh := sess.snap, sess.refs, loader != sess.refLoader
		if fresh {
			// The request was written for the old page. Go on counting
			// from its refs, so none of them names an element here.
			sess.refs, sess.refLoader = refState{next: sess.refs.next}, loader
		}
		snap, err := sess.takeSnapshot(ctx)
		if err != nil {
			if fresh {
				sess.refLoader = "" // still a new page to the next request
			}
			return tabs
		}
		if fresh {
			out = append(out, capped(screen("new page loaded, earlier refs are gone; what you can act on now:", snap))...)
		} else {
			sess.refs.keep(refs)
			out = append(out, capped(changeLines(old, snap))...)
		}
	}
	sess.told = now
	return out
}

// keep adds the refs of old that r lacks. The request was written before
// the agent heard of the late change, and may name an element that is only
// hidden now: a wait for it to go, or a click that still works.
func (r refState) keep(old refState) {
	for ref, id := range old.refs {
		if _, ok := r.refs[ref]; ok {
			continue
		}
		r.refs[ref] = id
		if d, ok := old.in[ref]; ok {
			r.in[ref] = d
		}
		if d, ok := old.shows[ref]; ok {
			r.shows[ref] = d
		}
	}
}

// moved says how the tab's URL and title differ from what was last told.
func moved(was, now place) []string {
	var out []string
	if now.url != was.url {
		out = append(out, "url is now "+now.url)
	}
	if now.title != was.title {
		out = append(out, fmt.Sprintf("title is now %q", now.title))
	}
	return out
}

// tell notes the place an open reported.
func (s *server) tell(t Tab) {
	if sess, err := s.lockSession(t.ID); err == nil {
		sess.told = place{t.URL, t.Title}
		sess.mu.Unlock()
	}
}
