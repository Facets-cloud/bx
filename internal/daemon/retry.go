package daemon

import (
	"errors"

	"github.com/Facets-cloud/bx/internal/exit"
)

// An error says whether the command can run again as it is (exit.RetrySafe)
// or may have acted on the page already (exit.RetryCheck), so an agent
// doesn't click Submit twice after a failure. The rule is fail-safe: an
// error is RetryCheck unless the op can't do anything twice, or the error
// is marked as having happened before bx sent the page anything but
// pointer moves (which bx makes before every action, to show where it acts).

// unsent marks err as having happened before bx sent the page anything
// but pointer moves: the tab or element wasn't there, a dialog was in the
// way, the element never became visible.
func unsent(err error) error {
	if err == nil {
		return nil
	}
	var e *exit.Error
	if !errors.As(err, &e) {
		e = &exit.Error{Code: exit.Upstream, Msg: err.Error()}
	}
	c := *e
	c.Retry = exit.RetrySafe
	return &c
}

// acted marks err as having come after bx sent the page something that
// counts, such as a field filled before the one that failed: the request
// is RetryCheck, even for a validation error.
func acted(err error) error {
	if err == nil {
		return nil
	}
	var e *exit.Error
	if !errors.As(err, &e) {
		e = &exit.Error{Code: exit.Upstream, Msg: err.Error()}
	}
	c := *e
	c.Retry = exit.RetryCheck
	return &c
}

// repeatableOps end the same way when they run twice, whatever they did
// before they failed: they read, change only bx's own settings or the
// browser's (emulate, mock, storage-change), have nothing left to do the
// second time (close, done), or only move the pointer (hover: bx moves it
// before every action too). fill is not one: it can click into a field,
// and a select or date input gets change again even when its value is
// already set. The batch scroll step is not one either: it scrolls to the
// end, and on an endless list the second time loads more.
var repeatableOps = map[string]bool{
	"status": true, "stop": true, "tabs": true, "show": true, "start": true, "done": true,
	"record-start": true, "record-stop": true, "close": true, "front": true,
	"read": true, "snapshot": true, "screenshot": true, "wait": true, "pdf": true,
	"console": true, "network": true, "storage": true, "performance": true,
	"hover": true, "mock": true, "emulate": true, "storage-change": true,
}

// repeatable reports whether op, with args a, ends the same way when it
// runs twice. goto to a URL does; back, forward and reload don't.
func repeatable(op string, a map[string]string) bool {
	if op == "goto" {
		switch a["url"] {
		case "back", "forward", "reload":
			return false
		}
		return true
	}
	return repeatableOps[op]
}

// retryFor says whether a request for op that failed with err can run
// again as it is.
func retryFor(op string, a map[string]string, err error) string {
	if repeatable(op, a) {
		return exit.RetrySafe
	}
	var e *exit.Error
	if !errors.As(err, &e) || e.Retry == exit.RetryCheck {
		return exit.RetryCheck
	}
	if e.Retry == exit.RetrySafe || e.Code == exit.Validation || e.Code == exit.Permission {
		return exit.RetrySafe
	}
	return exit.RetryCheck
}

// batchRetry says whether a batch whose steps before failed all ran, and
// whose step failed with err, can run again as it is: only when the steps
// that ran end the same way run twice, and the failed one can run again.
func batchRetry(ran []Step, failed Step, err error) string {
	for _, st := range ran {
		if !repeatable(st.Action, map[string]string{"url": st.URL}) {
			return exit.RetryCheck
		}
	}
	return retryFor(failed.Action, map[string]string{"url": failed.URL}, err)
}
