package main

// leader.go — multi-replica leader election for the scheduler via a
// Postgres session-level advisory lock (pg_try_advisory_lock).
//
// Design: exactly one scheduler replica holds the lock at a time; only the
// holder fires cron jobs (Runner.mayRun). The lock is SESSION-scoped: if
// the holder's DB connection dies (crash, network partition, failover) the
// lock is released automatically and a standby replica's acquisition loop
// picks it up — no TTL, no stale fencing tokens. While holding, the elector
// heartbeats the connection (SELECT 1); a dead connection flips Holds() to
// false immediately so in-flight ticks stop firing before a standby takes
// over. On reconnection the elector re-enters the acquisition loop.
//
// The lock key is hashtext(lockName) — stable within one Postgres cluster,
// namespaced per scheduler deployment (default "pfaengine-scheduler",
// override with SCHEDULER_LOCK_NAME). When DATABASE_URL is unset the
// scheduler runs in single-instance mode (leader == nil) and preserves the
// Wave-3 behavior.

import (
	"context"
	"database/sql"
	"log"
	"sync"
	"time"
)

// Elector runs the advisory-lock acquisition/heartbeat loop.
type Elector struct {
	db       *sql.DB
	lockName string

	// retry is the poll interval between acquisition attempts when the
	// lock is not held (or after losing the connection); heartbeat is the
	// liveness-check interval while holding. Both are fields (not consts)
	// so tests can compress the timings.
	retry     time.Duration
	heartbeat time.Duration

	mu    sync.Mutex
	holds bool

	stopCh chan struct{}
	doneCh chan struct{}
	once   sync.Once
}

// NewElector builds an elector for lockName on db. Run must be started in
// a goroutine; Stop releases the lock and waits for the loop to exit.
func NewElector(db *sql.DB, lockName string) *Elector {
	return &Elector{
		db: db, lockName: lockName,
		retry: 2 * time.Second, heartbeat: 5 * time.Second,
		stopCh: make(chan struct{}), doneCh: make(chan struct{}),
	}
}

// Holds reports whether this instance currently holds the leader lock.
// Job ticks check this immediately before firing.
func (e *Elector) Holds() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.holds
}

func (e *Elector) setHolds(v bool) {
	e.mu.Lock()
	e.holds = v
	e.mu.Unlock()
}

// Run is the acquisition loop: dial a dedicated connection, try the lock,
// heartbeat while held, re-acquire after loss, exit on Stop.
func (e *Elector) Run() {
	defer close(e.doneCh)
	for {
		select {
		case <-e.stopCh:
			return
		default:
		}
		conn, err := e.db.Conn(context.Background())
		if err != nil {
			e.setHolds(false)
			log.Printf("scheduler: leader lock %q: conn failed: %v — retrying in %s", e.lockName, err, e.retry)
			if !sleepOrStop(e.retry, e.stopCh) {
				return
			}
			continue
		}
		e.holdLoop(conn)
		_ = conn.Close()
		e.setHolds(false)
		if !sleepOrStop(e.retry, e.stopCh) {
			return
		}
	}
}

// holdLoop makes one acquisition attempt on conn; while the lock is held it
// heartbeats until the connection drops or Stop is called.
func (e *Elector) holdLoop(conn *sql.Conn) {
	ctx := context.Background()
	var got bool
	if err := conn.QueryRowContext(ctx,
		`SELECT pg_try_advisory_lock(hashtext($1))`, e.lockName).Scan(&got); err != nil {
		log.Printf("scheduler: leader lock %q: try failed: %v", e.lockName, err)
		return
	}
	if !got {
		return // a peer holds it — standby mode, poll again after retry
	}
	e.setHolds(true)
	log.Printf("scheduler: leader lock %q ACQUIRED — this instance fires jobs", e.lockName)
	defer func() {
		// Best-effort explicit release; on a dead connection the session
		// lock is dropped by Postgres itself.
		_, _ = conn.ExecContext(context.Background(),
			`SELECT pg_advisory_unlock(hashtext($1))`, e.lockName)
		e.setHolds(false)
		log.Printf("scheduler: leader lock %q released/lost — this instance is standby", e.lockName)
	}()
	for {
		select {
		case <-e.stopCh:
			return
		case <-time.After(e.heartbeat):
			// Verify the lock on OUR OWN session, not just connectivity:
			// database/sql may transparently retry a dead connection with a
			// fresh one (driver.ErrBadConn), and a bare SELECT 1 would then
			// succeed while the session-scoped lock is already gone.
			var n int
			err := conn.QueryRowContext(ctx,
				`SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND pid = pg_backend_pid()`).Scan(&n)
			if err != nil {
				log.Printf("scheduler: leader lock %q heartbeat failed: %v", e.lockName, err)
				return
			}
			if n == 0 {
				log.Printf("scheduler: leader lock %q no longer held on this session (failover?)", e.lockName)
				return
			}
		}
	}
}

// Stop releases the lock and blocks until the loop has exited.
func (e *Elector) Stop() {
	e.once.Do(func() { close(e.stopCh) })
	<-e.doneCh
}

func sleepOrStop(d time.Duration, stop <-chan struct{}) bool {
	select {
	case <-stop:
		return false
	case <-time.After(d):
		return true
	}
}
