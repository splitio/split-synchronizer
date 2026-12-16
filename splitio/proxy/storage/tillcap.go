package storage

import "sync"

// tillCaps holds the restore-time ceilings on the till served to SDKs. After a restore from Redis, items above a
// committed cursor can be present (the writer freezes a cursor while later data keeps writing). They stay in the
// storage, but until the first sync succeeds the till served for incremental requests is capped at the cursor, so
// an SDK asks again from the cursor and gets them redelivered by the sync. The zero value is ready to use.
type tillCaps struct {
	mtx    sync.RWMutex
	caps   map[string]int64
	filter map[string]bool
}

// set caps the till served for key at cn.
func (t *tillCaps) set(key string, cn int64) {
	t.setWithFilter(key, cn, false)
}

func (t *tillCaps) setWithFilter(key string, cn int64, filter bool) {
	t.mtx.Lock()
	defer t.mtx.Unlock()
	if t.caps == nil {
		t.caps = map[string]int64{}
		t.filter = map[string]bool{}
	}
	t.caps[key] = cn
	t.filter[key] = filter
}

// lift removes every ceiling.
func (t *tillCaps) lift() {
	t.mtx.Lock()
	t.caps = nil
	t.filter = nil
	t.mtx.Unlock()
}

func (t *tillCaps) liftKey(key string) {
	t.mtx.Lock()
	delete(t.caps, key)
	delete(t.filter, key)
	t.mtx.Unlock()
}

// apply returns till limited to the ceiling for key, and never below since. It returns till unchanged when key has no
// ceiling.
func (t *tillCaps) apply(key string, till, since int64) int64 {
	c, ok := t.get(key)
	if !ok || till <= c {
		return till
	}
	return max(c, since)
}

// get returns the cap, including an explicitly persisted zero.
func (t *tillCaps) get(key string) (int64, bool) {
	t.mtx.RLock()
	defer t.mtx.RUnlock()
	c, ok := t.caps[key]
	return c, ok
}

func (t *tillCaps) filtering(key string) bool {
	t.mtx.RLock()
	defer t.mtx.RUnlock()
	return t.filter[key]
}

// any reports whether at least one serving cap is active.
func (t *tillCaps) any() bool {
	t.mtx.RLock()
	defer t.mtx.RUnlock()
	return len(t.caps) != 0
}

// copy returns a consistent copy for guarded snapshot capture.
func (t *tillCaps) copy() map[string]int64 {
	t.mtx.RLock()
	defer t.mtx.RUnlock()
	out := make(map[string]int64, len(t.caps))
	for key, cn := range t.caps {
		out[key] = cn
	}
	return out
}
