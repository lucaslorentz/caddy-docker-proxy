package utils

import (
	"sync"
)

// StringInt64CMap is a concurrent map implementation of map[string]int64
type StringInt64CMap struct {
	mutex    sync.RWMutex
	internal map[string]int64
}

func NewStringInt64CMap() *StringInt64CMap {
	return &StringInt64CMap{
		mutex:    sync.RWMutex{},
		internal: map[string]int64{},
	}
}

// Set map value
func (m *StringInt64CMap) Set(key string, value int64) {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	m.internal[key] = value
}

// Get map value or default
func (m *StringInt64CMap) Get(key string) int64 {
	m.mutex.RLock()
	defer m.mutex.RUnlock()
	return m.internal[key]
}

// Delete map value
func (m *StringInt64CMap) Delete(key string) {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	delete(m.internal, key)
}

// DeleteFunc deletes the values whose key matches del
func (m *StringInt64CMap) DeleteFunc(del func(key string) bool) {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	for key := range m.internal {
		if del(key) {
			delete(m.internal, key)
		}
	}
}
