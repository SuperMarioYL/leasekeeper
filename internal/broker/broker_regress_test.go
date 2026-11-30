package broker_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"

	"github.com/SuperMarioYL/leasekeeper/internal/broker"
)

// TestGPUAliasCannotBypassExclusivity is the regression for the gpu ids written
// as "gpu:0" and "gpu:00": a resource id is a number, so both spellings must
// name the one lease. It reproduced on v0.1.0 as two grants on one GPU.
func TestGPUAliasCannotBypassExclusivity(t *testing.T) {
	_, cl := newTestBroker(t)
	ctx := context.Background()

	if got, err := cl.Acquire(ctx, "a", mustResource(t, "gpu:0"), 0, true, time.Second, nil); err != nil || got.Verdict != broker.Granted {
		t.Fatalf("a takes the gpu: %+v err=%v", got, err)
	}
	got, err := cl.Acquire(ctx, "b", mustResource(t, "gpu:00"), 0, false, 0, nil)
	if err != nil {
		t.Fatalf("b asks for the same gpu: %v", err)
	}
	if got.Verdict != broker.DeniedHeld || got.Holder != "a" {
		t.Fatalf("second spelling of one GPU = %+v, want denied_held by a", got)
	}
}

// TestHandOffRetargetsRemainingWaiters is the regression for a hand-off that
// left every other waiter still pointing at the previous holder. On v0.1.0 the
// graph named an agent holding nothing and then refused a safe acquire as a
// cycle.
func TestHandOffRetargetsRemainingWaiters(t *testing.T) {
	_, cl := newTestBroker(t)
	ctx := context.Background()
	port := mustResource(t, "port:8080")
	fileC := mustResource(t, "file:src/c.go")

	if got, err := cl.Acquire(ctx, "a", port, 0, true, time.Second, nil); err != nil || got.Verdict != broker.Granted {
		t.Fatalf("a takes the port: %+v err=%v", got, err)
	}
	if got, err := cl.Acquire(ctx, "c", fileC, 0, true, time.Second, nil); err != nil || got.Verdict != broker.Granted {
		t.Fatalf("c takes the file: %+v err=%v", got, err)
	}

	served := make(chan broker.Result, 1)
	go func() {
		res, err := cl.Acquire(ctx, "b", port, 0, true, 3*time.Second, nil)
		if err == nil {
			served <- res
		}
	}()
	waitForEdge(t, cl, "b", "a")

	stillQueued := make(chan broker.Result, 1)
	go func() {
		res, err := cl.Acquire(ctx, "c", port, 0, true, 3*time.Second, nil)
		if err == nil {
			stillQueued <- res
		}
	}()
	waitForEdge(t, cl, "c", "a")

	// a lets the port go. The queue is FIFO, so b is served and c keeps waiting.
	if res, err := cl.Release(ctx, "a", port); err != nil || res.Verdict != broker.Released {
		t.Fatalf("a releases the port: %+v err=%v", res, err)
	}
	select {
	case res := <-served:
		if res.Verdict != broker.Granted {
			t.Fatalf("b was not served after the hand-off: %+v", res)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("b was never served after the hand-off")
	}

	// c is still queued, and it now waits on b — not on a, who holds nothing.
	waitForEdge(t, cl, "c", "b")
	status, err := cl.Status(ctx)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	for _, e := range status.Edges {
		if e.Holder == "a" {
			t.Fatalf("wait-for graph names a, who holds nothing: %+v", status.Edges)
		}
	}

	// So a's request for c's file is a normal deny, not a phantom cycle.
	got, err := cl.Acquire(ctx, "a", fileC, 0, false, 0, nil)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if got.Verdict == broker.DeniedCycle {
		t.Fatalf("safe acquire refused as a cycle: %+v", got)
	}
	select {
	case <-stillQueued:
	default:
	}
}

// TestSecondWaitForSameResourceIsRefused is the regression for two queued
// acquires by one agent on one resource: the second overwrote the queue's
// pointer, so the first became an orphan that was handed every later release.
// On v0.1.0 a release was immediately followed by a phantom re-grant.
func TestSecondWaitForSameResourceIsRefused(t *testing.T) {
	_, cl := newTestBroker(t)
	ctx := context.Background()
	port := mustResource(t, "port:8080")

	if got, err := cl.Acquire(ctx, "a", port, 0, true, time.Second, nil); err != nil || got.Verdict != broker.Granted {
		t.Fatalf("a takes the port: %+v err=%v", got, err)
	}

	// Notify fires after the broker has recorded the first waiter, so this is a
	// deterministic rendezvous rather than a sleep.
	queued := make(chan struct{}, 1)
	first := make(chan broker.Result, 1)
	go func() {
		res, err := cl.Acquire(ctx, "b", port, 0, true, 5*time.Second, func(broker.Result) {
			select {
			case queued <- struct{}{}:
			default:
			}
		})
		if err == nil {
			first <- res
		}
	}()
	select {
	case <-queued:
	case <-time.After(3 * time.Second):
		t.Fatal("the first wait was never queued")
	}

	second, err := cl.Acquire(ctx, "b", port, 0, true, time.Second, nil)
	if err != nil {
		t.Fatalf("second wait: %v", err)
	}
	if second.Verdict != broker.Error {
		t.Fatalf("second wait for the same resource = %+v, want an error verdict", second)
	}

	// The first waiter is still served in order.
	if res, err := cl.Release(ctx, "a", port); err != nil || res.Verdict != broker.Released {
		t.Fatalf("a releases the port: %+v err=%v", res, err)
	}
	select {
	case res := <-first:
		if res.Verdict != broker.Granted {
			t.Fatalf("first waiter was not granted: %+v", res)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("first waiter was never granted")
	}

	// And handing it back leaves nothing behind: no orphan to re-grant it.
	if res, err := cl.Release(ctx, "b", port); err != nil || res.Verdict != broker.Released {
		t.Fatalf("b releases the port: %+v err=%v", res, err)
	}
	status, err := cl.Status(ctx)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if len(status.Leases) != 0 {
		t.Fatalf("a lease reappeared with no waiter: %+v", status.Leases)
	}
	if len(status.Edges) != 0 {
		t.Fatalf("a wait edge outlived its waiter: %+v", status.Edges)
	}
}

// TestDisconnectedWaiterIsDropped is the regression for a client that dies
// while queued. On v0.1.0 the broker kept the waiter until its own timeout and
// granted it the lease, leaving a TTL-0 lease nobody could release.
func TestDisconnectedWaiterIsDropped(t *testing.T) {
	brk, cl := newTestBroker(t)
	ctx := context.Background()
	port := mustResource(t, "port:8080")

	if got, err := cl.Acquire(ctx, "a", port, 0, true, time.Second, nil); err != nil || got.Verdict != broker.Granted {
		t.Fatalf("a takes the port: %+v err=%v", got, err)
	}

	conn, err := net.Dial("unix", brk.Path())
	if err != nil {
		t.Fatalf("dial broker: %v", err)
	}
	request := []byte(`{"op":"acquire","agent":"ghost","resource":"port:8080","wait":true,"timeout_sec":30}` + "\n")
	if _, err := conn.Write(request); err != nil {
		t.Fatalf("send acquire: %v", err)
	}
	// The queued notice is written after the broker records the wait, so it is
	// the handshake that says the waiter exists.
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		t.Fatalf("no queued notice: %v", err)
	}
	var notice broker.Response
	if err := json.Unmarshal(line, &notice); err != nil {
		t.Fatalf("malformed queued notice %q: %v", line, err)
	}
	if !notice.Queued {
		t.Fatalf("first reply = %+v, want a queued notice", notice)
	}
	waitForEdge(t, cl, "ghost", "a")

	// The agent dies while queued.
	conn.Close()

	// The broker must notice the dropped connection and forget the waiter.
	waitFor(t, func() bool {
		status, err := cl.Status(ctx)
		return err == nil && len(status.Edges) == 0
	})

	// So a release leaves nothing held on behalf of the vanished agent.
	if res, err := cl.Release(ctx, "a", port); err != nil || res.Verdict != broker.Released {
		t.Fatalf("a releases the port: %+v err=%v", res, err)
	}
	status, err := cl.Status(ctx)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if len(status.Leases) != 0 {
		t.Fatalf("lease granted to a disconnected client: %+v", status.Leases)
	}
}

// TestNegativeTTLIsRejected is the regression for a negative --ttl being read as
// "held until released". On v0.1.0 the lease was granted with no expiry.
func TestNegativeTTLIsRejected(t *testing.T) {
	_, cl := newTestBroker(t)
	ctx := context.Background()
	quota := mustResource(t, "quota:api")

	got, err := cl.Acquire(ctx, "a", quota, -time.Minute, true, time.Second, nil)
	if err != nil {
		t.Fatalf("acquire with a negative ttl: %v", err)
	}
	if got.Verdict != broker.Error {
		t.Fatalf("negative ttl = %+v, want an error verdict", got)
	}
	status, err := cl.Status(ctx)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if len(status.Leases) != 0 {
		t.Fatalf("a rejected acquire still created a lease: %+v", status.Leases)
	}

	// TTL 0 keeps meaning "held until released".
	if got, err := cl.Acquire(ctx, "a", quota, 0, true, time.Second, nil); err != nil || got.Verdict != broker.Granted {
		t.Fatalf("ttl 0 acquire: %+v err=%v", got, err)
	}
	status, err = cl.Status(ctx)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if len(status.Leases) != 1 || status.Leases[0].TTLSec != 0 {
		t.Fatalf("ttl 0 lease = %+v, want one lease with no expiry", status.Leases)
	}
}
