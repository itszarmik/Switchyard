package promptcache

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// Entry is what a position of a prefix chain records: the deployment
// whose provider cache holds the prefix, the tokens the provider reported
// as cached or written for it, and when it was recorded. Nothing else is
// stored.
type Entry struct {
	// Deployment is the deployment id, model@provider; "" is a miss.
	Deployment string
	// Tokens is the cached plus written input tokens.
	Tokens int64
	// Unix is the time of the record, in Unix seconds.
	Unix int64
}

// set reports whether e is a recorded entry rather than a miss.
func (e Entry) set() bool { return e.Deployment != "" }

// Store holds affinity entries. Implementations are safe for concurrent
// use, and every method honors its context's deadline.
type Store interface {
	// Get returns the entry of each key, at the same index; a zero Entry
	// is a miss.
	Get(ctx context.Context, keys []string) ([]Entry, error)
	// Set stores entries[i] under keys[i], each for ttl, replacing what
	// was there.
	Set(ctx context.Context, keys []string, entries []Entry, ttl time.Duration) error
	// Delete removes keys.
	Delete(ctx context.Context, keys []string) error
}

// encode is an entry's Redis value: v1|tokens|unix|deployment. The
// deployment comes last, so that nothing it holds can be misread.
func (e Entry) encode() string {
	return "v1|" + strconv.FormatInt(e.Tokens, 10) + "|" + strconv.FormatInt(e.Unix, 10) + "|" + e.Deployment
}

// decodeEntry parses encode's form; anything else is a miss.
func decodeEntry(s string) (Entry, bool) {
	rest, ok := strings.CutPrefix(s, "v1|")
	if !ok {
		return Entry{}, false
	}
	parts := strings.SplitN(rest, "|", 3)
	if len(parts) != 3 || parts[2] == "" {
		return Entry{}, false
	}
	tokens, err1 := strconv.ParseInt(parts[0], 10, 64)
	unix, err2 := strconv.ParseInt(parts[1], 10, 64)
	if err1 != nil || err2 != nil || tokens < 0 {
		return Entry{}, false
	}
	return Entry{Deployment: parts[2], Tokens: tokens, Unix: unix}, true
}

// MemoryStore is an in-process Store for storage.mode memory: an LRU of
// at most maxEntries entries, each with its own expiry. Entries are lost
// on restart and not shared by replicas. Every operation is O(1) per key.
type MemoryStore struct {
	clock      func() time.Time
	maxEntries int

	mu    sync.Mutex
	order *list.List // of *memoryItem, most recently used first
	items map[string]*list.Element
}

// memoryItem is one entry of a MemoryStore.
type memoryItem struct {
	key     string
	entry   Entry
	expires time.Time
}

// NewMemoryStore returns an empty MemoryStore that holds at most
// maxEntries entries (at least 1) and reads the time from clock (nil
// means time.Now).
func NewMemoryStore(maxEntries int, clock func() time.Time) *MemoryStore {
	if clock == nil {
		clock = time.Now
	}
	return &MemoryStore{
		clock:      clock,
		maxEntries: max(maxEntries, 1),
		order:      list.New(),
		items:      make(map[string]*list.Element),
	}
}

// Get returns each key's entry; an expired one is removed and a miss. A
// hit makes the entry the most recently used.
func (s *MemoryStore) Get(_ context.Context, keys []string) ([]Entry, error) {
	now := s.clock()
	out := make([]Entry, len(keys))
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, k := range keys {
		el, ok := s.items[k]
		if !ok {
			continue
		}
		it := el.Value.(*memoryItem)
		if !now.Before(it.expires) {
			s.order.Remove(el)
			delete(s.items, k)
			continue
		}
		s.order.MoveToFront(el)
		out[i] = it.entry
	}
	return out, nil
}

// Set stores each entry, evicting the least recently used entries beyond
// maxEntries.
func (s *MemoryStore) Set(_ context.Context, keys []string, entries []Entry, ttl time.Duration) error {
	if len(keys) != len(entries) {
		return errors.New("promptcache: memory set: keys and entries differ in length")
	}
	if ttl <= 0 {
		return fmt.Errorf("promptcache: memory set: ttl %s is not positive", ttl)
	}
	expires := s.clock().Add(ttl)
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, k := range keys {
		if el, ok := s.items[k]; ok {
			it := el.Value.(*memoryItem)
			it.entry, it.expires = entries[i], expires
			s.order.MoveToFront(el)
			continue
		}
		s.items[k] = s.order.PushFront(&memoryItem{key: k, entry: entries[i], expires: expires})
		for s.order.Len() > s.maxEntries {
			last := s.order.Back()
			s.order.Remove(last)
			delete(s.items, last.Value.(*memoryItem).key)
		}
	}
	return nil
}

// Delete removes keys.
func (s *MemoryStore) Delete(_ context.Context, keys []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range keys {
		if el, ok := s.items[k]; ok {
			s.order.Remove(el)
			delete(s.items, k)
		}
	}
	return nil
}

// Len returns the number of entries held, expired ones included until
// they are read.
func (s *MemoryStore) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.order.Len()
}

// RedisStore is a Store in the state Redis instance (storage.mode
// redis), so that every replica sees the same affinity. Each entry is one
// string key holding Entry.encode's form, with an expiry. A lookup is one
// MGET and a record one pipeline of SET … PX.
type RedisStore struct {
	client *redis.Client
}

// NewRedisStore returns a Store over client, the state instance. The
// client must be built with ContextTimeoutEnabled set, so that every call
// honors its context's deadline: the gateway bounds lookups with
// prompt_cache.lookup_timeout.
func NewRedisStore(client *redis.Client) *RedisStore { return &RedisStore{client: client} }

// Get reads keys with one MGET. A value that does not decode is a miss.
func (s *RedisStore) Get(ctx context.Context, keys []string) ([]Entry, error) {
	out := make([]Entry, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	vals, err := s.client.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, fmt.Errorf("promptcache: redis mget: %w", err)
	}
	for i, v := range vals {
		if str, ok := v.(string); ok && i < len(out) {
			out[i], _ = decodeEntry(str)
		}
	}
	return out, nil
}

// Set writes every entry with SET … PX ttl in one pipeline. A ttl below a
// millisecond is rounded up to one.
func (s *RedisStore) Set(ctx context.Context, keys []string, entries []Entry, ttl time.Duration) error {
	if len(keys) != len(entries) {
		return errors.New("promptcache: redis set: keys and entries differ in length")
	}
	if ttl <= 0 {
		return fmt.Errorf("promptcache: redis set: ttl %s is not positive", ttl)
	}
	ttl = max(ttl, time.Millisecond)
	_, err := s.client.Pipelined(ctx, func(p redis.Pipeliner) error {
		for i, k := range keys {
			p.Set(ctx, k, entries[i].encode(), ttl)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("promptcache: redis set: %w", err)
	}
	return nil
}

// Delete removes keys with one DEL.
func (s *RedisStore) Delete(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	if err := s.client.Del(ctx, keys...).Err(); err != nil {
		return fmt.Errorf("promptcache: redis del: %w", err)
	}
	return nil
}

// Compile-time checks.
var (
	_ Store = (*MemoryStore)(nil)
	_ Store = (*RedisStore)(nil)
)
