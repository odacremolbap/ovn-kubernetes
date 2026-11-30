// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
)

func TestStartupWaiterUsesNodeStartupTimeout(t *testing.T) {
	if got := newStartupWaiter().timeout; got != types.NodeStartupTimeout {
		t.Fatalf("expected the gateway startup waits to get %v, got %v", types.NodeStartupTimeout, got)
	}
}

func TestStartupWaiterTimesOut(t *testing.T) {
	waiter := newStartupWaiterWithTimeout(100 * time.Millisecond)
	var postCalled atomic.Bool
	waiter.AddWait(func() (bool, error) { return false, nil }, func() error {
		postCalled.Store(true)
		return nil
	})

	start := time.Now()
	err := waiter.Wait()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected a deadline error, got %v", err)
	}
	// The poll interval is 500 ms, so a wait that ignored its timeout would take
	// at least that long.
	if elapsed := time.Since(start); elapsed >= 500*time.Millisecond {
		t.Fatalf("expected the wait to stop at its 100ms timeout, it took %v", elapsed)
	}
	if postCalled.Load() {
		t.Fatal("expected no post-wait function after a timeout")
	}
}

func TestStartupWaiterKeepsPollingUntilReady(t *testing.T) {
	waiter := newStartupWaiterWithTimeout(5 * time.Second)
	var calls atomic.Int32
	var postCalls atomic.Int32
	waiter.AddWait(func() (bool, error) { return calls.Add(1) >= 2, nil }, func() error {
		postCalls.Add(1)
		return nil
	})

	if err := waiter.Wait(); err != nil {
		t.Fatalf("expected the wait to succeed, got %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("expected 2 readiness checks, got %d", got)
	}
	if got := postCalls.Load(); got != 1 {
		t.Fatalf("expected the post-wait function once, got %d", got)
	}
}

func TestStartupWaiterReturnsErrors(t *testing.T) {
	checkErr := errors.New("check failed")
	postErr := errors.New("post-wait failed")
	tests := []struct {
		name    string
		waitFn  waitFunc
		postFn  postWaitFunc
		wantErr error
	}{
		{
			name:    "an error from the readiness check ends the wait",
			waitFn:  func() (bool, error) { return false, checkErr },
			wantErr: checkErr,
		},
		{
			name:    "an error from the post-wait function is returned",
			waitFn:  func() (bool, error) { return true, nil },
			postFn:  func() error { return postErr },
			wantErr: postErr,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			waiter := newStartupWaiterWithTimeout(5 * time.Second)
			waiter.AddWait(tc.waitFn, tc.postFn)
			if err := waiter.Wait(); !errors.Is(err, tc.wantErr) {
				t.Fatalf("expected %v, got %v", tc.wantErr, err)
			}
		})
	}
}
