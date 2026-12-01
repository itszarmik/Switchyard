package cache

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

// testKey is the stream key of the tests.
var testKey = StreamKey{Exact: "k"}

// follow reads a follower to its end and returns its events.
func follow(t *testing.T, r *StreamFollower) ([]string, StreamEnd, any) {
	t.Helper()
	var got []string
	for {
		data, comment, end, result := r.Next(context.Background())
		if end != Running {
			return got, end, result
		}
		if comment {
			got = append(got, ": "+string(data))
			continue
		}
		got = append(got, string(data))
	}
}

func TestStreamCoalescerReplayAndFollow(t *testing.T) {
	var c StreamCoalescer
	f, leader, _ := c.Join(testKey, 1<<20, time.Time{}, 0)
	if !leader {
		t.Fatal("the first caller does not lead")
	}
	// An early follower and a late one, which joins after two events.
	early, lead, _ := c.Join(testKey, 1<<20, time.Time{}, 0)
	if lead || early != f {
		t.Fatal("the second caller does not follow")
	}
	re := early.Follow()
	defer re.Close()
	f.Start("meta")
	f.Send([]byte("e1"))
	f.Comment("keep-alive")
	late, _, _ := c.Join(testKey, 1<<20, time.Time{}, 0)
	rl := late.Follow()
	defer rl.Close()
	if n := c.Followers(); n != 2 {
		t.Errorf("followers %d", n)
	}
	var wg sync.WaitGroup
	results := make([][]string, 2)
	for i, r := range []*StreamFollower{re, rl} {
		wg.Go(func() {
			meta, end := r.Start(context.Background())
			if meta != "meta" || end != Running {
				t.Errorf("start %v %v", meta, end)
			}
			got, end, result := follow(t, r)
			if end != Done || result != "usage" {
				t.Errorf("end %v result %v", end, result)
			}
			results[i] = got
		})
	}
	f.Send([]byte("e2"))
	f.End(Done, "usage")
	wg.Wait()
	want := fmt.Sprint([]string{"e1", ": keep-alive", "e2"})
	for i, got := range results {
		if fmt.Sprint(got) != want {
			t.Errorf("follower %d got %v, want %v", i, got, want)
		}
	}
	// The ended flight is gone: the next caller leads a new one.
	if g, leader, _ := c.Join(testKey, 1<<20, time.Time{}, 0); !leader || g == f {
		t.Error("an ended flight was joined")
	}
}

func TestStreamCoalescerAbandoned(t *testing.T) {
	var c StreamCoalescer
	f, _, _ := c.Join(testKey, 100, time.Time{}, 0)
	g, _, _ := c.Join(testKey, 100, time.Time{}, 0)
	r := g.Follow()
	defer r.Close()
	go f.End(Failed, nil) // never started: abandoned whatever the leader says
	if _, end := r.Start(context.Background()); end != Abandoned {
		t.Errorf("end %v, want Abandoned", end)
	}
}

func TestStreamCoalescerWindow(t *testing.T) {
	var c StreamCoalescer
	f, _, _ := c.Join(testKey, 10, time.Time{}, 0)
	g, _, _ := c.Join(testKey, 10, time.Time{}, 0)
	behind := g.Follow()
	defer behind.Close()
	h, _, _ := c.Join(testKey, 10, time.Time{}, 0)
	unstarted := h.Follow()
	defer unstarted.Close()
	f.Start(nil)
	if _, end := behind.Start(context.Background()); end != Running {
		t.Fatal("start")
	}
	f.Send([]byte("12345"))
	f.Send([]byte("67890"))
	f.Send([]byte("abcde")) // 15 bytes: the first event is dropped
	// A follower at event 0 has fallen behind the window.
	if _, _, end, _ := behind.Next(context.Background()); end != Lagged {
		t.Errorf("behind: %v, want Lagged", end)
	}
	// One that had not started cannot replay from the start.
	if _, end := unstarted.Start(context.Background()); end != Overflow {
		t.Errorf("unstarted: %v, want Overflow", end)
	}
	// Nobody joins an overflowed flight; the caller serves itself.
	if g, leader, _ := c.Join(testKey, 10, time.Time{}, 0); g != nil || leader {
		t.Error("an overflowed flight was joined")
	}
	// The newest event is always kept, even alone over the bound.
	f.Send([]byte("a very long event"))
	f.End(Done, nil)
	if f.bytes != len("a very long event") || len(f.events) != 1 {
		t.Errorf("buffer %d bytes, %d events", f.bytes, len(f.events))
	}
}

func TestStreamCoalescerCanceled(t *testing.T) {
	var c StreamCoalescer
	f, _, _ := c.Join(testKey, 10, time.Time{}, 0)
	g, _, _ := c.Join(testKey, 10, time.Time{}, 0)
	r := g.Follow()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, end := r.Start(ctx); end != Canceled {
		t.Errorf("start: %v", end)
	}
	r.Close()
	r.Close() // idempotent
	if n := c.Followers(); n != 0 {
		t.Errorf("followers %d after close", n)
	}
	f.Start(nil)
	r2 := f.Follow()
	ctx2, cancel2 := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel2()
	if _, _, end, _ := r2.Next(ctx2); end != Canceled {
		t.Errorf("next: %v", end)
	}
	f.End(Gone, nil)
	f.End(Done, nil) // later ends are ignored
	if _, _, end, _ := r2.Next(context.Background()); end != Gone {
		t.Errorf("end %v, want Gone", end)
	}
}

// TestStreamCoalescerConcurrent runs a leader against many followers
// joining at random points, under the race detector: every follower sees
// every event, in order.
func TestStreamCoalescerConcurrent(t *testing.T) {
	var c StreamCoalescer
	f, _, _ := c.Join(testKey, 1<<20, time.Time{}, 0)
	const n, events = 30, 200
	var wg sync.WaitGroup
	for i := range n {
		g, leader, _ := c.Join(testKey, 1<<20, time.Time{}, 0)
		if leader || g == nil {
			t.Fatal("join")
		}
		r := g.Follow()
		wg.Go(func() {
			defer r.Close()
			if _, end := r.Start(context.Background()); end != Running {
				t.Errorf("follower %d: %v", i, end)
				return
			}
			got, end, _ := follow(t, r)
			if end != Done || len(got) != events {
				t.Errorf("follower %d: %d events, end %v", i, len(got), end)
				return
			}
			for j, ev := range got {
				if ev != fmt.Sprint(j) {
					t.Errorf("follower %d: event %d is %s", i, j, ev)
					return
				}
			}
		})
	}
	f.Start(nil)
	for j := range events {
		f.Send([]byte(fmt.Sprint(j)))
	}
	f.End(Done, nil)
	wg.Wait()
}

// TestStreamCoalescerSealDeclineHandOff: a sealed flight takes no new
// follower; a declined flight sends its waiting followers to their own
// calls; a handed-off flight's last follower stops it.
func TestStreamCoalescerSealDeclineHandOff(t *testing.T) {
	var c StreamCoalescer
	f, _, _ := c.Join(testKey, 100, time.Time{}, 0)
	f.Start(nil)
	f.Seal()
	if g, leader, _ := c.Join(testKey, 100, time.Time{}, 0); g != nil || leader {
		t.Error("a sealed flight was joined")
	}
	f.End(Done, nil)

	d, _, _ := c.Join(testKey, 100, time.Time{}, 0)
	g, _, _ := c.Join(testKey, 100, time.Time{}, 0)
	r := g.Follow()
	go d.End(Declined, nil)
	if _, end := r.Start(context.Background()); end != Declined {
		t.Errorf("start %v, want Declined", end)
	}
	r.Close()

	h, _, _ := c.Join(testKey, 100, time.Time{}, 0)
	if h.HandOff(func() { t.Error("stopped without followers") }) {
		t.Error("handed off before starting, without followers")
	}
	j, _, _ := c.Join(testKey, 100, time.Time{}, 0)
	rf := j.Follow()
	h.Start(nil)
	stopped := 0
	if !h.HandOff(func() { stopped++ }) {
		t.Fatal("not handed off with a follower attached")
	}
	if stopped != 0 {
		t.Fatal("stopped early")
	}
	rf.Close()
	rf.Close()
	if stopped != 1 {
		t.Errorf("stopped %d times after the last follower left, want 1", stopped)
	}
	h.End(Gone, nil)
}

// TestStreamCoalescerNoCopy: events are kept by reference, and a flight of
// up to eight events allocates nothing but itself.
func TestStreamCoalescerNoCopy(t *testing.T) {
	var c StreamCoalescer
	data := [][]byte{[]byte("a"), []byte("b"), []byte("c")}
	allocs := testing.AllocsPerRun(100, func() {
		f, _, _ := c.Join(testKey, 1<<20, time.Time{}, 0)
		f.Start(nil)
		for _, d := range data {
			f.Send(d)
		}
		f.End(Done, nil)
	})
	if allocs > 1 {
		t.Errorf("%v allocations per flight, want 1", allocs)
	}
}

// TestStreamCoalescerHandOffSeals: a handed-off flight takes no new
// follower, before and after its last follower stopped it.
func TestStreamCoalescerHandOffSeals(t *testing.T) {
	var c StreamCoalescer
	f, _, _ := c.Join(testKey, 100, time.Time{}, 0)
	g, _, _ := c.Join(testKey, 100, time.Time{}, 0)
	r := g.Follow()
	f.Start(nil)
	if !f.HandOff(func() {}) {
		t.Fatal("not handed off")
	}
	if j, leader, _ := c.Join(testKey, 100, time.Time{}, 0); j != nil || leader {
		t.Error("a handed-off flight was joined")
	}
	r.Close()
	if j, leader, _ := c.Join(testKey, 100, time.Time{}, 0); j != nil || leader {
		t.Error("a stopped flight was joined")
	}
	f.End(Gone, nil)
	if _, leader, _ := c.Join(testKey, 100, time.Time{}, 0); !leader {
		t.Error("an ended flight's key did not lead a new one")
	}
}

// TestStreamCoalescerDeadlines: a caller follows a flight only when the
// leader's deadline costs it at most a tenth of its own timeout.
func TestStreamCoalescerDeadlines(t *testing.T) {
	now := time.Now()
	const T = 60 * time.Second
	for _, tc := range []struct {
		name     string
		leader   time.Time
		follower time.Time
		timeout  time.Duration
		joins    bool
	}{
		{"same SDK timeout, 1s later", now.Add(T), now.Add(T + time.Second), T, true},
		{"just within a tenth", now.Add(T), now.Add(T + T/10), T, true},
		{"past a tenth", now.Add(T), now.Add(T + T/10 + time.Millisecond), T, false},
		{"earlier deadline than the leader", now.Add(T), now.Add(time.Second), time.Second, true},
		{"2s leader, 120s follower", now.Add(2 * time.Second), now.Add(120 * time.Second), 120 * time.Second, false},
		{"leader without a deadline", time.Time{}, now.Add(T), T, true},
		{"follower without a deadline", now.Add(T), time.Time{}, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var c StreamCoalescer
			f, _, _ := c.Join(testKey, 100, tc.leader, T)
			g, leader, late := c.Join(testKey, 100, tc.follower, tc.timeout)
			if leader || (g == f) != tc.joins || late == tc.joins {
				t.Errorf("follower: flight %v, leader %v, late %v; want joins %v", g != nil, leader, late, tc.joins)
			}
			f.End(Done, nil)
		})
	}
}
