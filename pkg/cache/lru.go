package cache

import (
	"container/list"
	"sync"
	"time"
)

type entry struct {
	key    uint64
	scope  string
	val    any
	exp    time.Time
	elem   *list.Element
	scoped *list.Element
}

type LRU struct {
	mu     sync.Mutex
	m      map[uint64]*entry
	l      *list.List
	max    int
	scopes map[string]*scopeState
}

type scopeState struct {
	limit int
	l     *list.List
}

func New(max int) *LRU {
	if max <= 0 {
		max = 1000
	}
	return &LRU{m: make(map[uint64]*entry, max), l: list.New(), max: max, scopes: map[string]*scopeState{}}
}

func (c *LRU) SetScopeLimit(scope string, limit int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if limit <= 0 {
		if st, ok := c.scopes[scope]; ok {
			for st.l.Len() > 0 {
				c.remove(st.l.Back().Value.(*entry))
			}
			delete(c.scopes, scope)
		}
		return
	}
	st, ok := c.scopes[scope]
	if !ok {
		st = &scopeState{l: list.New()}
		c.scopes[scope] = st
	}
	st.limit = limit
	c.enforceScope(scope)
}

func (c *LRU) Get(key uint64) (any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[key]
	if !ok {
		return nil, false
	}
	if time.Now().After(e.exp) {
		c.remove(e)
		return nil, false
	}
	c.l.MoveToFront(e.elem)
	if st, ok := c.scopes[e.scope]; ok && e.scoped != nil {
		st.l.MoveToFront(e.scoped)
	}
	return e.val, true
}

func (c *LRU) Put(key uint64, val any, ttl time.Duration) {
	c.PutScoped(key, "", val, ttl)
}

func (c *LRU) PutScoped(key uint64, scope string, val any, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	exp := time.Now().Add(ttl)
	if e, ok := c.m[key]; ok {
		if e.scope != scope {
			c.detach(e)
			e.scope = scope
			c.attach(e)
		}
		e.val = val
		e.exp = exp
		c.l.MoveToFront(e.elem)
		if st, ok := c.scopes[e.scope]; ok && e.scoped != nil {
			st.l.MoveToFront(e.scoped)
		}
		c.enforceScope(e.scope)
		return
	}
	e := &entry{key: key, scope: scope, val: val, exp: exp}
	e.elem = c.l.PushFront(e)
	c.m[key] = e
	c.attach(e)
	c.enforceScope(scope)
	for len(c.m) > c.max {
		back := c.l.Back()
		if back == nil {
			break
		}
		c.remove(back.Value.(*entry))
	}
}

func (c *LRU) attach(e *entry) {
	if st, ok := c.scopes[e.scope]; ok {
		e.scoped = st.l.PushFront(e)
	}
}

func (c *LRU) detach(e *entry) {
	if e.scoped != nil {
		if st, ok := c.scopes[e.scope]; ok {
			st.l.Remove(e.scoped)
		}
		e.scoped = nil
	}
}

func (c *LRU) enforceScope(scope string) {
	st, ok := c.scopes[scope]
	if !ok || st.limit <= 0 {
		return
	}
	for st.l.Len() > st.limit {
		back := st.l.Back()
		if back == nil {
			return
		}
		c.remove(back.Value.(*entry))
	}
}

func (c *LRU) remove(e *entry) {
	delete(c.m, e.key)
	if e.elem != nil {
		c.l.Remove(e.elem)
		e.elem = nil
	}
	c.detach(e)
}

// shardCount stripes the cache over this many independent shards. It must be a
// power of two so keys map to shards with a mask instead of a division.
const shardCount = 16

// ShardedLRU is an LRU cache striped over shardCount independent shards. A key
// always lands on the same shard, so every operation on a key is
// single-shard, while concurrent operations on different keys run in parallel
// instead of serializing on one mutex. It does not support scopes; the
// database layer only uses Get and Put.
type ShardedLRU struct {
	shards [shardCount]*lruShard
	max    int
}

type lruShard struct {
	mu  sync.Mutex
	m   map[uint64]*entry
	l   *list.List
	max int
}

// NewSharded returns a sharded LRU holding at most max entries (approximately
// max/shardCount per shard).
func NewSharded(max int) *ShardedLRU {
	if max <= 0 {
		max = 1000
	}
	c := &ShardedLRU{max: max}
	perShard := max/shardCount + 1
	for i := range c.shards {
		c.shards[i] = &lruShard{m: make(map[uint64]*entry, perShard), l: list.New(), max: perShard}
	}
	return c
}

func (c *ShardedLRU) shard(key uint64) *lruShard {
	return c.shards[key&uint64(shardCount-1)]
}

// Get returns the value for key if present and not expired, marking it as the
// most recently used entry on its shard.
func (c *ShardedLRU) Get(key uint64) (any, bool) {
	return c.shard(key).get(key)
}

// Put stores key with val and ttl on its shard, evicting the shard's least
// recently used entry when over capacity.
func (c *ShardedLRU) Put(key uint64, val any, ttl time.Duration) {
	c.shard(key).put(key, val, ttl)
}

func (s *lruShard) get(key uint64) (any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.m[key]
	if !ok {
		return nil, false
	}
	if time.Now().After(e.exp) {
		s.remove(e)
		return nil, false
	}
	s.l.MoveToFront(e.elem)
	return e.val, true
}

func (s *lruShard) put(key uint64, val any, ttl time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	exp := time.Now().Add(ttl)
	if e, ok := s.m[key]; ok {
		e.val = val
		e.exp = exp
		s.l.MoveToFront(e.elem)
		return
	}
	e := &entry{key: key, val: val, exp: exp}
	e.elem = s.l.PushFront(e)
	s.m[key] = e
	for len(s.m) > s.max {
		back := s.l.Back()
		if back == nil {
			break
		}
		s.remove(back.Value.(*entry))
	}
}

func (s *lruShard) remove(e *entry) {
	delete(s.m, e.key)
	if e.elem != nil {
		s.l.Remove(e.elem)
		e.elem = nil
	}
}
