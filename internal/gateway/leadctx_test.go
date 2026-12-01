package gateway

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"
)

// The lazy leader context against the context contract and the hand-over.

// TestLeadCtxSemantics checks the leader context against the
// context contract and the hand-over: Done/Err/Cause/AfterFunc of
// derived contexts on a client cancel without hand-over, on a hand-over
// (detached: the client going away does not end it), at the cap, and
// after the request ended.
func TestLeadCtxSemantics(t *testing.T) {
	type key struct{}
	t.Run("client gone, no hand-over", func(t *testing.T) {
		parent, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		var c *leadCtx
		c = &leadCtx{parent: parent, onParentDone: func() { c.cancel() }}
		defer c.end()
		child, cc := context.WithCancel(context.WithValue(c, key{}, 1))
		defer cc()
		fired := make(chan struct{})
		stop := context.AfterFunc(child, func() { close(fired) })
		defer stop()
		cancel()
		select {
		case <-child.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("derived context not ended by the client going away")
		}
		<-fired
		if !errors.Is(child.Err(), context.Canceled) || !errors.Is(context.Cause(child), context.Canceled) || !errors.Is(c.Err(), context.Canceled) {
			t.Errorf("child err %v cause %v, leader err %v", child.Err(), context.Cause(child), c.Err())
		}
		if v := child.Value(key{}); v != 1 {
			t.Errorf("value %v", v)
		}
	})
	t.Run("handed over: client gone does not end it, the cap does", func(t *testing.T) {
		parent, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		var c *leadCtx
		c = &leadCtx{parent: parent, onParentDone: func() {
			if !errors.Is(parent.Err(), context.DeadlineExceeded) {
				c.detach() // as handOff does
			}
		}}
		defer c.end()
		child, cc := context.WithCancel(context.WithValue(c, key{}, 1))
		defer cc()
		cancel() // client gone
		time.Sleep(30 * time.Millisecond)
		if child.Err() != nil || c.Err() != nil {
			t.Fatalf("handed-over context ended by the client going away: child %v leader %v", child.Err(), c.Err())
		}
		if dl, ok := child.Deadline(); !ok || time.Until(dl) > 150*time.Millisecond {
			t.Errorf("child deadline %v %v", dl, ok)
		}
		select {
		case <-child.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("the cap did not end the derived context")
		}
		if !errors.Is(child.Err(), context.DeadlineExceeded) || !errors.Is(c.Err(), context.DeadlineExceeded) {
			t.Errorf("at the cap: child %v leader %v", child.Err(), c.Err())
		}
	})
	t.Run("concurrent watchers", func(t *testing.T) {
		parent, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		c := &leadCtx{parent: parent, onParentDone: func() {}}
		defer c.end()
		var wg sync.WaitGroup
		dones := make([]<-chan struct{}, 32)
		for i := range dones {
			wg.Go(func() {
				ch, cc := context.WithTimeout(c, time.Hour)
				defer cc()
				dones[i] = c.Done()
				_ = c.Err()
				_ = c.Value(key{})
				<-ch.Done()
			})
		}
		wg.Wait()
		for i := 1; i < len(dones); i++ {
			if dones[i] != dones[0] {
				t.Fatal("Done returned different channels")
			}
		}
	})
	t.Run("used after the request ended", func(t *testing.T) {
		parent, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		c := &leadCtx{parent: parent, onParentDone: func() {}}
		c.end() // the request ended before anything watched
		runtime.GC()
		select {
		case <-c.Done():
		default:
			t.Errorf("leader context used after its request ended looks alive: err %v", c.Err())
		}
	})
}
