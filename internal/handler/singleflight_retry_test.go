package handler

import (
	"sync/atomic"
	"testing"
	"time"
)

// holdFirstLeaderInCleanup makes the first singleflight leader to finish
// stay between its wg.Done and its map cleanup until the returned leave is
// called (or the test ends); inWindow is closed once it is there. Later
// leaders are not held.
func holdFirstLeaderInCleanup(t *testing.T) (inWindow <-chan struct{}, leave func()) {
	t.Helper()
	in, out := make(chan struct{}), make(chan struct{})
	var first, left atomic.Bool
	sfTestHookAfterDone = func() {
		if first.CompareAndSwap(false, true) {
			close(in)
			<-out
		}
	}
	leave = func() {
		if left.CompareAndSwap(false, true) {
			close(out)
		}
	}
	t.Cleanup(func() {
		leave()
		sfTestHookAfterDone = nil
	})
	return in, leave
}

type sfRet struct {
	res     sfResult
	shared  bool
	waiters int
}

// A caller that has the result of a finished call and asks again with
// DoAfter must not be handed that result a second time, also while the
// finished call is still in the map (its leader signals Done before it
// removes the entry, on purpose). It leads a new call; a second caller
// retrying the same finished call joins that new call; and the finished
// call's leader, removing its entry late, leaves the new call alone.
func TestSFGroup_DoAfterLeadsPastTheFinishedCall(t *testing.T) {
	g := newSFGroup()
	const key = "k"
	inWindow, leave := holdFirstLeaderInCleanup(t)

	leaderDone := make(chan struct{})
	go func() {
		defer close(leaderDone)
		g.DoAfter(key, nil, func() sfResult { return sfResult{blobHash: "stale"} })
	}()
	select {
	case <-inWindow:
	case <-time.After(5 * time.Second):
		t.Fatal("the leader never reached its cleanup window")
	}

	// A plain caller in the window joins the finished call, as Do always did.
	res, shared, _, stale := g.DoAfter(key, nil, func() sfResult {
		t.Error("a caller in the cleanup window ran fn")
		return sfResult{}
	})
	if !shared || res.blobHash != "stale" || stale == nil {
		t.Fatalf("in the window: res=%+v shared=%v call=%p, want the finished call's result", res, shared, stale)
	}

	inFresh, releaseFresh := make(chan struct{}), make(chan struct{})
	retry := make(chan sfRet, 1)
	go func() {
		res, shared, waiters, _ := g.DoAfter(key, stale, func() sfResult {
			close(inFresh)
			<-releaseFresh
			return sfResult{blobHash: "fresh"}
		})
		retry <- sfRet{res, shared, waiters}
	}()
	select {
	case <-inFresh:
	case r := <-retry:
		t.Fatalf("the retry got %+v (shared=%v) without running fn: it was handed the finished call again", r.res, r.shared)
	case <-time.After(5 * time.Second):
		t.Fatal("the retry neither ran fn nor returned")
	}

	waitJoined := func(n int, who string) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); sfWaiters(g, key) != n; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: %d waiters on the retry's call, want %d", who, sfWaiters(g, key), n)
			}
		}
	}
	join := func(prev *sfCall, who string) chan sfRet {
		out := make(chan sfRet, 1)
		go func() {
			res, shared, waiters, _ := g.DoAfter(key, prev, func() sfResult {
				t.Errorf("%s ran fn; want it to join the retry's call", who)
				return sfResult{}
			})
			out <- sfRet{res, shared, waiters}
		}()
		return out
	}
	second := join(stale, "a second retry of the finished call")
	waitJoined(1, "second retry")

	// The finished call's leader removes its entry only now.
	leave()
	<-leaderDone
	third := join(nil, "a plain caller after the finished call's cleanup")
	waitJoined(2, "plain caller")

	close(releaseFresh)
	if r := <-retry; r.shared || r.res.blobHash != "fresh" || r.waiters != 2 {
		t.Errorf("retry: %+v, want its own result, not shared, 2 waiters", r)
	}
	for who, ch := range map[string]chan sfRet{"second retry": second, "plain caller": third} {
		if r := <-ch; !r.shared || r.res.blobHash != "fresh" {
			t.Errorf("%s: %+v, want the retry's result, shared", who, r)
		}
	}
	g.mu.Lock()
	n := len(g.calls)
	g.mu.Unlock()
	if n != 0 {
		t.Errorf("%d calls left in the map, want 0", n)
	}
}
