package cache

import (
	"context"
	"hash/maphash"
	"sync"
	"time"
)

// StreamCoalescer shares one upstream stream among identical concurrent
// streaming misses (DESIGN §11.2), as Coalescer does for non-streaming
// ones: the first request leads and streams to its client while every
// event it sends is kept in its flight; the others follow, replaying the
// flight from its first event, then following it live. It is in-process,
// keyed by the caller (the exact key, and whatever else must match for two
// streams to be byte-identical). The zero value is ready to use, and it is
// safe for concurrent use.
//
// A flight keeps the leader's event bytes by reference, not copies: the
// leader must never modify an event's bytes once sent. It holds at most
// maxBytes of them. Once it is full, the oldest events are dropped: a
// follower that has not sent anything yet cannot replay from the start and
// makes its own call (Overflow), one that has fallen behind the window
// ends (Lagged), and no new follower joins. The leader never waits for a
// follower. A flight costs its leader one allocation for up to eight
// events, and its map is sharded, so a stream nobody follows stays cheap.
type StreamCoalescer struct {
	seedOnce sync.Once
	seed     maphash.Seed
	shards   [streamShards]streamShard
}

// streamShards is how many independently locked maps hold the flights.
const streamShards = 16

// streamShard is one lock and map of flights.
type streamShard struct {
	mu      sync.Mutex
	flights map[StreamKey]*StreamFlight
}

// StreamKey identifies the streams that may share: the exact cache key,
// and what else shapes the bytes of a stream (stream_options as sent).
type StreamKey struct {
	Exact, Options string
}

// shard returns the shard of k.
func (c *StreamCoalescer) shard(k StreamKey) *streamShard {
	c.seedOnce.Do(func() { c.seed = maphash.MakeSeed() })
	return &c.shards[maphash.String(c.seed, k.Exact)%streamShards]
}

// StreamEnd is how a flight ended, or how a follower's stream did.
type StreamEnd int

// Flight ends.
const (
	// Running: the flight has not ended.
	Running StreamEnd = iota
	// Done: the stream completed; a follower ends its own with [DONE].
	Done
	// Failed: the stream ended with the error event the leader sent,
	// which is the flight's last event.
	Failed
	// Expired: the stream reached its leader's deadline, the flight's cap;
	// its last event is the timeout error event the leader sent.
	Expired
	// Abandoned: the leader never started streaming (its call failed
	// before the first event, or it answered with an error); followers
	// make their own calls.
	Abandoned
	// Declined: the leader's answer may not be shared (its route was
	// downgraded by a budget, so it is not the answer the key names);
	// followers make their own calls.
	Declined
	// Gone: the stream stopped before its end because no request needed
	// it any more, or its leader's request ended before it started
	// streaming; followers end theirs with an error of their own.
	Gone
	// Overflow, for a follower only: the buffer passed its bound before
	// the follower sent anything; it makes its own call.
	Overflow
	// Lagged, for a follower only: it fell behind the buffer's window.
	Lagged
	// Canceled, for a follower only: its own context ended.
	Canceled
)

// StreamFlight is one leader's stream that followers replay.
type StreamFlight struct {
	c        *StreamCoalescer
	key      StreamKey
	maxBytes int
	// deadline is the leader's: the flight ends then at the latest.
	deadline time.Time

	mu sync.Mutex
	// started is set, with meta, once the leader started streaming.
	started bool
	meta    any
	// events holds the window of events kept, the first being event
	// number base; bytes is their size. It starts in inline.
	inline [8]streamEvent
	events []streamEvent
	base   int
	bytes  int
	// sealed is set when no follower may join any more, though the flight
	// goes on (its answer is known not to be cacheable).
	sealed bool
	// end is how the flight ended, with result, once it has.
	end    StreamEnd
	result any
	// wake is closed when anything changes, then cleared; it exists only
	// while a follower waits.
	wake chan struct{}
	// followers counts the followers that joined and have not finished.
	followers int
	// handedOff is set once the leader's request ended while followers
	// remained (see HandOff); stop is then called when the last leaves.
	handedOff bool
	stop      func()
}

// streamEvent is one event sent to the leader's client: SSE data, or a
// comment (a keep-alive).
type streamEvent struct {
	data    []byte
	comment bool
}

// Join returns the flight of key: a new one, with leader true, when none
// is in flight, else the one in flight, which the caller follows. A
// caller's deadline and timeout (its whole time; zero for none) say
// whether following suits it: a flight ends at its leader's deadline, so
// a caller follows only when that costs it at most a tenth of its own
// timeout, that is when the leader's deadline is no earlier than the
// caller's minus timeout/10 (always when the caller's deadline is no
// later than the leader's, or the leader has none). Otherwise Join
// returns nil and late true. It also returns nil when the flight in
// flight can no longer be joined (its buffer dropped its first events, it
// was sealed or declined). The caller then streams on its own,
// uncoalesced. maxBytes bounds a new flight's buffer.
func (c *StreamCoalescer) Join(key StreamKey, maxBytes int, deadline time.Time, timeout time.Duration) (f *StreamFlight, leader, late bool) {
	s := c.shard(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	if f := s.flights[key]; f != nil {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.base > 0 || f.sealed || f.end != Running {
			return nil, false, false
		}
		if !f.deadline.IsZero() && (deadline.IsZero() || f.deadline.Before(deadline.Add(-timeout/10))) {
			return nil, false, true
		}
		f.followers++
		return f, false, false
	}
	if s.flights == nil {
		s.flights = make(map[StreamKey]*StreamFlight)
	}
	f = &StreamFlight{c: c, key: key, maxBytes: maxBytes, deadline: deadline}
	f.events = f.inline[:0]
	s.flights[key] = f
	return f, true, false
}

// Followers returns how many followers are streaming from, or waiting on,
// flights in progress: a readiness signal for tests, and a gauge.
func (c *StreamCoalescer) Followers() int {
	n := 0
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.Lock()
		for _, f := range s.flights {
			f.mu.Lock()
			n += f.followers
			f.mu.Unlock()
		}
		s.mu.Unlock()
	}
	return n
}

// Start marks the leader's stream started, with meta, what followers need
// to start theirs (the response headers).
func (f *StreamFlight) Start(meta any) {
	f.mu.Lock()
	f.started, f.meta = true, meta
	f.notify()
	f.mu.Unlock()
}

// Send keeps one data event the leader sent, by reference: data must not
// be modified afterwards.
func (f *StreamFlight) Send(data []byte) { f.add(streamEvent{data: data}) }

// Comment keeps one comment the leader sent, such as a keep-alive.
func (f *StreamFlight) Comment(text string) { f.add(streamEvent{data: []byte(text), comment: true}) }

// Seal stops new followers from joining; those attached carry on.
func (f *StreamFlight) Seal() {
	f.mu.Lock()
	f.sealed = true
	f.mu.Unlock()
}

// add appends ev to the buffer, dropping the oldest events while it holds
// more than maxBytes, always keeping the newest.
func (f *StreamFlight) add(ev streamEvent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.end != Running {
		return
	}
	f.events = append(f.events, ev)
	f.bytes += len(ev.data)
	drop := 0
	for f.bytes > f.maxBytes && drop < len(f.events)-1 {
		f.bytes -= len(f.events[drop].data)
		f.events[drop] = streamEvent{}
		drop++
	}
	if drop > 0 {
		f.events = f.events[drop:]
		f.base += drop
	}
	f.notify()
}

// HandOff is called when the leader's request ends (its deadline, or its
// client going away) while its stream may still be running. When the
// stream has started and followers are attached, the flight goes on for
// them: HandOff reports true, and stop is called once the last of them
// leaves (or at once, should none remain by then). Otherwise it reports
// false, and the caller stops the stream. A handed-off flight is sealed.
func (f *StreamFlight) HandOff(stop func()) bool {
	f.mu.Lock()
	if !f.started || f.end != Running || f.followers == 0 {
		f.mu.Unlock()
		return false
	}
	// Sealed: those attached carry on, no one new joins a stream its
	// leader no longer needs (a new identical request makes its own call).
	f.handedOff, f.stop, f.sealed = true, stop, true
	f.mu.Unlock()
	return true
}

// End ends the flight, as end (Done, Failed, Abandoned, Declined or
// Gone), with result, what followers that complete need (the usage): no
// follower joins it from now on, and those that follow it finish. The
// leader must call it exactly once, even when it panics; later calls are
// ignored. A flight that never started ends Abandoned, unless declined.
func (f *StreamFlight) End(end StreamEnd, result any) {
	s := f.c.shard(f.key)
	s.mu.Lock()
	if s.flights[f.key] == f {
		delete(s.flights, f.key)
	}
	s.mu.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.end != Running {
		return
	}
	if !f.started && end != Declined {
		end = Abandoned
	}
	f.end, f.result = end, result
	f.notify()
}

// notify wakes the followers waiting. The caller holds f.mu.
func (f *StreamFlight) notify() {
	if f.wake != nil {
		close(f.wake)
		f.wake = nil
	}
}

// waitLocked returns the channel closed at the next change. The caller
// holds f.mu.
func (f *StreamFlight) waitLocked() <-chan struct{} {
	if f.wake == nil {
		f.wake = make(chan struct{})
	}
	return f.wake
}

// StreamFollower is one follower's position in a flight.
type StreamFollower struct {
	f    *StreamFlight
	pos  int
	done bool
}

// Follow returns a follower of f, which the caller joined (Join with
// leader false). It must be closed.
func (f *StreamFlight) Follow() *StreamFollower { return &StreamFollower{f: f} }

// Close ends the follower. The last follower of a flight its leader
// handed off stops the flight's stream (see HandOff).
func (r *StreamFollower) Close() {
	if r.done {
		return
	}
	r.done = true
	f := r.f
	f.mu.Lock()
	f.followers--
	var stop func()
	if f.followers == 0 && f.handedOff {
		stop, f.stop = f.stop, nil
		f.sealed = true
	}
	f.mu.Unlock()
	if stop != nil {
		stop()
	}
}

// Start waits until the leader starts streaming and returns its meta and
// Running, or why the follower cannot follow: Abandoned (the leader never
// started), Declined (the leader's answer may not be shared), Overflow
// (the buffer dropped its first events before the follower started) or
// Canceled (ctx ended). From Running on, the follower's position is the
// flight's first event.
func (r *StreamFollower) Start(ctx context.Context) (any, StreamEnd) {
	f := r.f
	for {
		f.mu.Lock()
		switch {
		case f.end == Declined:
			f.mu.Unlock()
			return nil, Declined
		case f.started && f.base > 0:
			f.mu.Unlock()
			return nil, Overflow
		case f.started:
			meta := f.meta
			f.mu.Unlock()
			return meta, Running
		case f.end != Running:
			f.mu.Unlock()
			return nil, Abandoned
		}
		wake := f.waitLocked()
		f.mu.Unlock()
		select {
		case <-wake:
		case <-ctx.Done():
			return nil, Canceled
		}
	}
}

// Next returns the follower's next event, waiting for it, and Running; or,
// once there is none left, how the stream ended: Done, Failed or Gone,
// with the flight's result; Lagged when the window has moved past the
// follower; Canceled when ctx ended. comment marks a comment event.
func (r *StreamFollower) Next(ctx context.Context) (data []byte, comment bool, end StreamEnd, result any) {
	f := r.f
	for {
		f.mu.Lock()
		i := r.pos - f.base
		switch {
		case i < 0:
			f.mu.Unlock()
			return nil, false, Lagged, nil
		case i < len(f.events):
			ev := f.events[i]
			r.pos++
			f.mu.Unlock()
			return ev.data, ev.comment, Running, nil
		case f.end != Running:
			end, result := f.end, f.result
			f.mu.Unlock()
			return nil, false, end, result
		}
		wake := f.waitLocked()
		f.mu.Unlock()
		select {
		case <-wake:
		case <-ctx.Done():
			return nil, false, Canceled, nil
		}
	}
}
