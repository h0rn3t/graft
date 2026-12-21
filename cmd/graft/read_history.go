package main

import (
	"crypto/rand"
	"slices"
	"sync"
)

// Each response forks an immutable snapshot. Concurrent readers never inherit
// source that was delivered only to another branch of the conversation.
type readHistories struct {
	mu     sync.Mutex
	recent []readHistory
}

type readHistory struct {
	handle string
	refs   []string
}

func (h *readHistories) fork(handle string) *readHistory {
	next := &readHistory{handle: rand.Text()}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, prior := range h.recent {
		if prior.handle == handle {
			next.refs = slices.Clone(prior.refs)
			break
		}
	}
	return next
}

func (h *readHistories) save(next *readHistory) {
	h.mu.Lock()
	defer h.mu.Unlock()
	const limit = 64
	if len(h.recent) == limit {
		h.recent = slices.Delete(h.recent, 0, 1)
	}
	h.recent = append(h.recent, *next)
}

// Only the final renderer knows what fit. Ignore partial bodies, pointers
// and any reference-like strings embedded in repository source.
func (h *readHistory) record(result readResult) {
	if h == nil || result.historyRef == "" || result.Code == "" || result.Unchanged {
		return
	}
	const limit = 256
	if len(h.refs) == limit {
		h.refs = h.refs[1:]
	}
	h.refs = append(h.refs, result.historyRef)
}
