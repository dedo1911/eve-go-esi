package esicache

import (
	"container/list"
	"context"
	"sync"
)

// Memory is a [Store] in this process's memory. It drops the entries that were
// used least recently.
type Memory struct {
	mu    sync.Mutex
	max   int
	size  int
	order *list.List // of *item, most recent first
	items map[string]*list.Element
}

type item struct {
	key   string
	value []byte
}

// NewMemory returns a Memory that holds up to maxBytes of responses. A response
// larger than that isn't stored.
func NewMemory(maxBytes int) *Memory {
	return &Memory{max: maxBytes, order: list.New(), items: map[string]*list.Element{}}
}

func (m *Memory) Get(_ context.Context, key string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	el, ok := m.items[key]
	if !ok {
		return nil, false
	}
	m.order.MoveToFront(el)
	return el.Value.(*item).value, true
}

func (m *Memory) Set(_ context.Context, key string, value []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if el, ok := m.items[key]; ok {
		m.remove(el)
	}
	if len(key)+len(value) > m.max {
		return
	}
	m.items[key] = m.order.PushFront(&item{key, value})
	m.size += len(key) + len(value)
	for m.size > m.max {
		m.remove(m.order.Back())
	}
}

func (m *Memory) remove(el *list.Element) {
	it := m.order.Remove(el).(*item)
	delete(m.items, it.key)
	m.size -= len(it.key) + len(it.value)
}
