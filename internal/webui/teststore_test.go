package webui

import (
	"sort"
	"sync"

	"github.com/guettli/agentloop/internal/webui/store"
)

// memBackend is an in-memory store.Backend for the webui tests. Production
// keeps the Web UI store in the config DB; these tests only need the Store's
// behaviour, not a file or a database.
type memBackend struct {
	mu      sync.Mutex
	objs    map[string]map[string][]byte
	pingErr error
}

func newMemBackend() *memBackend {
	return &memBackend{objs: map[string]map[string][]byte{}}
}

func (m *memBackend) Get(kind, key string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objs[kind][key]
	return append([]byte(nil), b...), ok, nil
}

func (m *memBackend) Put(kind, key string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.objs[kind] == nil {
		m.objs[kind] = map[string][]byte{}
	}
	m.objs[kind][key] = append([]byte(nil), data...)
	return nil
}

func (m *memBackend) Delete(kind, key string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.objs[kind][key]
	delete(m.objs[kind], key)
	return ok, nil
}

func (m *memBackend) List(kind string) ([]store.Object, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []store.Object
	for k, v := range m.objs[kind] {
		out = append(out, store.Object{Key: k, Data: append([]byte(nil), v...)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

func (m *memBackend) Ping() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pingErr
}

// newTestStore returns a Web UI store on a fresh memBackend.
func newTestStore(opts ...store.Option) *store.Store {
	return store.NewWithBackend(newMemBackend(), opts...)
}
