package main

import (
	"context"
	"testing"

	"github.com/munisp/pfaengine/internal/transfer"
	wf "github.com/munisp/pfaengine/internal/workflow"
)

// TestEnqueueNilStarter: without TEMPORAL_HOST_PORT the enqueue helper is
// a no-op — the direct path is the default and nothing panics.
func TestEnqueueNilStarter(t *testing.T) {
	tr := &transfer.Request{ID: "trf-1", TenantID: "t1"}
	enqueueTransferWorkflow(context.Background(), nil, tr) // must not panic
}

// TestEnqueueDegradesOnDialFailure: with a starter pointing at a dead
// Temporal server the enqueue error is swallowed (logged) — the transfer
// response path is never broken by Temporal being down.
func TestEnqueueDegradesOnDialFailure(t *testing.T) {
	st := &wf.Starter{HostPort: "127.0.0.1:1", Namespace: "default", TaskQueue: wf.DefaultTaskQueue}
	st.DialTimeout = 1 // nanoseconds: force a fast dial failure
	st.RetryAfter = 0  // default cache window
	tr := &transfer.Request{ID: "trf-2", TenantID: "t1", RSAPIN: "PEN1", Value: 1000}
	enqueueTransferWorkflow(context.Background(), st, tr) // must not panic/propagate
}
