package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

// testDB opens the live Postgres and applies the job_run migration.
func testDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL unset")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	migration, err := os.ReadFile("../../db/migrations/0014_scheduler.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(migration)); err != nil {
		t.Fatalf("apply 0014_scheduler.sql: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func waitFor(t *testing.T, what string, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func fastElector(db *sql.DB, name string) *Elector {
	e := NewElector(db, name)
	e.retry = 50 * time.Millisecond
	e.heartbeat = 50 * time.Millisecond
	return e
}

// TestLeaderElectionFailover: two electors sharing one DB — exactly one
// holds the lock at any moment; when the holder stops, the standby takes
// over.
func TestLeaderElectionFailover(t *testing.T) {
	db := testDB(t)
	lock := "pfaengine-scheduler-test-failover"

	e1 := fastElector(db, lock)
	go e1.Run()
	defer e1.Stop()
	e2 := fastElector(db, lock)
	go e2.Run()
	defer e2.Stop()

	// One (and only one) acquires.
	waitFor(t, "one leader", 10*time.Second, func() bool {
		return e1.Holds() != e2.Holds()
	})
	time.Sleep(300 * time.Millisecond) // stability: never both
	if e1.Holds() && e2.Holds() {
		t.Fatal("split brain: both electors hold the lock")
	}

	// Fail the leader over; the standby must take the lock.
	leader, standby := e1, e2
	if e2.Holds() {
		leader, standby = e2, e1
	}
	leader.Stop()
	waitFor(t, "standby takeover", 10*time.Second, standby.Holds)
	if leader.Holds() {
		t.Fatal("stopped leader must not hold the lock")
	}
}

// TestLeaderLockLossMidRun: when the lock-holding connection is killed
// (simulating a network partition/crash), the elector detects the loss,
// flips to standby, and a competitor takes over. Runners gated on the
// electors fire only while leader.
func TestLeaderLockLossMidRun(t *testing.T) {
	db := testDB(t)
	lock := "pfaengine-scheduler-test-lockloss"

	e1 := fastElector(db, lock)
	e1.retry = 400 * time.Millisecond // after the kill, e2 must win the race
	go e1.Run()
	defer e1.Stop()
	waitFor(t, "e1 leader", 10*time.Second, e1.Holds)

	// Find the backend PID holding the advisory lock, then kill it.
	var pid int
	waitFor(t, "lock visible in pg_locks", 10*time.Second, func() bool {
		err := db.QueryRow(
			`SELECT pid FROM pg_locks WHERE locktype = 'advisory' AND pid <> pg_backend_pid() LIMIT 1`,
		).Scan(&pid)
		return err == nil
	})

	// A competitor polls for the lock so e1 cannot transparently re-acquire.
	e2 := fastElector(db, lock)
	go e2.Run()
	defer e2.Stop()

	if _, err := db.Exec(`SELECT pg_terminate_backend($1)`, pid); err != nil {
		t.Fatalf("terminate lock holder backend: %v", err)
	}
	waitFor(t, "e1 detects lock loss", 10*time.Second, func() bool { return !e1.Holds() })
	waitFor(t, "e2 takeover", 10*time.Second, e2.Holds)

	// Jobs gated on the dead leader do not fire; the new leader fires.
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"job": "test-lockloss", "started_at": time.Now().UTC(),
			"summary": map[string]any{"ok": true},
		})
	}))
	defer srv.Close()

	standby := &Runner{
		baseURL: srv.URL, token: "t", tenant: "t1", client: srv.Client(),
		running: map[string]bool{}, db: db, leader: e1, instance: "standby",
	}
	standby.runHTTPJob("test-lockloss", "/api/v1/jobs/test")
	if got := atomic.LoadInt32(&calls); got != 0 {
		t.Fatalf("standby replica fired %d job calls", got)
	}
	active := &Runner{
		baseURL: srv.URL, token: "t", tenant: "t1", client: srv.Client(),
		running: map[string]bool{}, db: db, leader: e2, instance: "leader",
	}
	active.runHTTPJob("test-lockloss", "/api/v1/jobs/test")
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("leader must fire exactly once, got %d", got)
	}
	if _, err := db.Exec(`DELETE FROM job_run WHERE job = 'test-lockloss'`); err != nil {
		t.Fatal(err)
	}
}

// TestTwoInstancesOneFiresPerTick: two full Runner replicas sharing one DB
// — only the lock holder's tick reaches member-svc.
func TestTwoInstancesOneFiresPerTick(t *testing.T) {
	db := testDB(t)
	lock := "pfaengine-scheduler-test-tworeplica"

	e1 := fastElector(db, lock)
	go e1.Run()
	defer e1.Stop()
	e2 := fastElector(db, lock)
	go e2.Run()
	defer e2.Stop()
	waitFor(t, "one leader", 10*time.Second, func() bool { return e1.Holds() != e2.Holds() })

	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"job": "test-tick", "started_at": time.Now().UTC(),
			"summary": map[string]any{"ok": true},
		})
	}))
	defer srv.Close()

	r1 := &Runner{baseURL: srv.URL, token: "t", tenant: "t1", client: srv.Client(),
		running: map[string]bool{}, db: db, leader: e1, instance: "replica-1"}
	r2 := &Runner{baseURL: srv.URL, token: "t", tenant: "t1", client: srv.Client(),
		running: map[string]bool{}, db: db, leader: e2, instance: "replica-2"}

	// Same tick on both replicas (parallel): exactly one must fire.
	done := make(chan struct{}, 2)
	go func() { r1.runHTTPJob("test-tick", "/api/v1/jobs/test"); done <- struct{}{} }()
	go func() { r2.runHTTPJob("test-tick", "/api/v1/jobs/test"); done <- struct{}{} }()
	<-done
	<-done
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("two replicas, one tick: want exactly 1 member-svc call, got %d", got)
	}
	if _, err := db.Exec(`DELETE FROM job_run WHERE job = 'test-tick'`); err != nil {
		t.Fatal(err)
	}
}

// TestAtomicGuardConcurrent hammers the atomic startRun guard from many
// goroutines against the live DB: exactly one insert wins.
func TestAtomicGuardConcurrent(t *testing.T) {
	db := testDB(t)
	if _, err := db.Exec(`DELETE FROM job_run WHERE job = 'test-race'`); err != nil {
		t.Fatal(err)
	}
	const n = 16
	wins := int32(0)
	done := make(chan struct{}, n)
	for i := 0; i < n; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			r := &Runner{db: db, tenant: "t1", instance: "racer"}
			id, ok, err := r.startRun("test-race", time.Now().UTC())
			if err != nil {
				t.Errorf("startRun: %v", err)
				return
			}
			if ok {
				atomic.AddInt32(&wins, 1)
				if id == 0 {
					t.Error("winning guard must return the job_run id")
				}
			}
		}()
	}
	for i := 0; i < n; i++ {
		<-done
	}
	if got := atomic.LoadInt32(&wins); got != 1 {
		t.Fatalf("atomic guard: want exactly 1 winner, got %d", got)
	}
	if _, err := db.Exec(`DELETE FROM job_run WHERE job = 'test-race'`); err != nil {
		t.Fatal(err)
	}
}

// TestSingleInstanceModeUnchanged: with no DATABASE_URL (and therefore no
// elector) every tick fires — the Wave-3 behavior is preserved.
func TestSingleInstanceModeUnchanged(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"job": "j", "started_at": time.Now().UTC(), "summary": map[string]any{"ok": true},
		})
	}))
	defer srv.Close()
	r := &Runner{
		baseURL: srv.URL, token: "t", tenant: "t1",
		client: srv.Client(), running: map[string]bool{}, // db nil, leader nil
	}
	if !r.mayRun() {
		t.Fatal("single-instance mode must always be allowed to run")
	}
	r.runHTTPJob("j", "/x")
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("single-instance run must fire, got %d calls", got)
	}
}
