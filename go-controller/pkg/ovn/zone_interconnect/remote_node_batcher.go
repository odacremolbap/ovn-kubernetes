// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package zoneinterconnect

import (
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
)

// remoteNodeBatcher queues one handler's writes for remote nodes and writes them together:
// one transaction per window, or as soon as maxSize nodes are queued.
//
// A new remote SB Chassis makes northd and every ovn-controller run a full recompute, because
// OVN (up to 26.09) has no incremental handler for it. Writes that arrive during a recompute
// are handled together in the next one, but a wave of node joins written one node at a time
// still keeps both recomputing back to back. Writing the wave in batches leaves about one
// recompute per window. The cost is that a new node becomes reachable up to one window later.
//
// A flush fails as a whole. Its nodes are then written one at a time, without queueing, until
// one such write succeeds, so one node with bad data cannot fail every later batch.
type remoteNodeBatcher[T any] struct {
	// what names the written rows in logs.
	what    string
	window  time.Duration
	maxSize int
	// apply writes the entries, keyed by node name, in one transaction.
	apply func(entries map[string]T) error
	// onFlushError gets the nodes of a failed flush. Their add had already returned success,
	// so the owner has to reconcile them again.
	onFlushError func(nodeNames []string)

	// flushMu is held while queued entries are written, while a node of a failed flush is
	// written on its own, and by remove. A node delete therefore never runs its cleanup while
	// a write of that node is in flight, and a direct write never races an older queued write
	// of the same node.
	flushMu sync.Mutex

	// mu protects the fields below. Take flushMu first when both are needed.
	mu      sync.Mutex
	pending map[string]T
	// failed holds the nodes of failed flushes that have not been written since.
	failed sets.Set[string]
	// timer is the armed window timer, if any.
	timer *time.Timer
	// scheduled is set from the add that starts a batch until a flush takes it.
	scheduled bool
	stopped   bool
}

func newRemoteNodeBatcher[T any](what string, window time.Duration, maxSize int,
	apply func(entries map[string]T) error, onFlushError func(nodeNames []string)) *remoteNodeBatcher[T] {
	return &remoteNodeBatcher[T]{
		what:         what,
		window:       window,
		maxSize:      maxSize,
		apply:        apply,
		onFlushError: onFlushError,
		pending:      map[string]T{},
		failed:       sets.New[string](),
	}
}

// add queues the node's entry, replacing an older one. A node of a failed flush, and any node
// once the batcher is stopped, is written at once with write instead, and its queued entry,
// which is older, is dropped.
func (b *remoteNodeBatcher[T]) add(nodeName string, entry T, write func() error) error {
	b.mu.Lock()
	if !b.stopped && !b.failed.Has(nodeName) {
		b.pending[nodeName] = entry
		b.scheduleLocked()
		b.mu.Unlock()
		return nil
	}
	delete(b.pending, nodeName)
	b.mu.Unlock()

	b.flushMu.Lock()
	defer b.flushMu.Unlock()
	if err := write(); err != nil {
		return err
	}
	b.mu.Lock()
	b.failed.Delete(nodeName)
	b.mu.Unlock()
	return nil
}

// scheduleLocked arms the window timer when a batch starts, and flushes at once when maxSize
// nodes are queued. b.mu must be held.
func (b *remoteNodeBatcher[T]) scheduleLocked() {
	if !b.scheduled {
		b.scheduled = true
		b.timer = time.AfterFunc(b.window, b.flush)
	}
	// With no armed timer, a flush is already on its way and takes the whole batch.
	if len(b.pending) >= b.maxSize && b.timer != nil {
		if b.timer.Stop() {
			go b.flush()
		}
		b.timer = nil
	}
}

// remove drops the node's queued entry and its failed mark. It waits for a write in flight,
// so the caller's cleanup of the node runs after any write of it.
func (b *remoteNodeBatcher[T]) remove(nodeName string) {
	b.flushMu.Lock()
	defer b.flushMu.Unlock()
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.pending, nodeName)
	b.failed.Delete(nodeName)
}

// stop waits for a write in flight and drops the queued entries. Later adds write at once.
func (b *remoteNodeBatcher[T]) stop() {
	b.flushMu.Lock()
	defer b.flushMu.Unlock()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.stopped = true
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
	}
	b.pending = map[string]T{}
}

// flush writes up to maxSize queued nodes in one transaction.
func (b *remoteNodeBatcher[T]) flush() {
	b.flushMu.Lock()
	entries := b.take()
	if len(entries) == 0 {
		b.flushMu.Unlock()
		return
	}
	nodeNames := sets.List(sets.KeySet(entries))
	start := time.Now()
	err := b.apply(entries)
	if err != nil {
		b.mu.Lock()
		b.failed.Insert(nodeNames...)
		b.mu.Unlock()
	}
	// onFlushError may wait for a node reconcile, which may itself wait for flushMu.
	b.flushMu.Unlock()

	if err != nil {
		// The error of a whole batch holds every operation and result of it, about 400 KB for
		// 500 SB chassis. The single-node writes that follow fail with errors of a few
		// operations each, which name the node that breaks the batch.
		klog.Errorf("Failed to write the %s of %d remote zone nodes in one transaction, each is retried on its own: %v",
			b.what, len(nodeNames), briefError{err: err})
		klog.V(5).Infof("Full error of the failed %s batch: %v", b.what, err)
		b.onFlushError(nodeNames)
		return
	}
	klog.Infof("Wrote the %s of %d remote zone nodes in one transaction in %s", b.what, len(nodeNames), time.Since(start))
}

// take removes up to maxSize entries from pending and returns them. Entries beyond maxSize
// are only left when nodes kept arriving while an earlier flush was writing; a full batch of
// them is flushed right away, a partial one after another window.
func (b *remoteNodeBatcher[T]) take() map[string]T {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
	}
	if b.stopped {
		return nil
	}
	if len(b.pending) <= b.maxSize {
		entries := b.pending
		b.pending = map[string]T{}
		b.scheduled = false
		return entries
	}
	entries := make(map[string]T, b.maxSize)
	for nodeName, entry := range b.pending {
		entries[nodeName] = entry
		delete(b.pending, nodeName)
		if len(entries) == b.maxSize {
			break
		}
	}
	if len(b.pending) >= b.maxSize {
		go b.flush()
	} else {
		b.timer = time.AfterFunc(b.window, b.flush)
	}
	return entries
}
