// Package pgtest gives each Postgres-backed test package a database of its own.
//
// go test runs packages in parallel, one process each. With one shared
// database, pgoffer's and postgresstore's contract tests truncated and migrated
// tables under each other: TRUNCATE takes ACCESS EXCLUSIVE, so one package's
// setup waited on the other's open work until its 15s deadline (nagus-0wj,
// pipeline #2646: "truncate: timeout: context deadline exceeded" in tests the
// change under test did not touch). A database per package removes the
// contention instead of tuning the timeout around it.
package pgtest

import (
	"context"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// EnvDSN names the variable holding the base DSN (CI and local runs).
const EnvDSN = "NAGUS_TEST_POSTGRES_DSN"

// DSN returns a DSN for the database <base>_<name>, creating it if needed,
// where <base> is the database named in NAGUS_TEST_POSTGRES_DSN. The test is
// skipped when that variable is unset, so machines without Postgres stay green.
// The role in the base DSN must be allowed to CREATE DATABASE (the official
// postgres image's POSTGRES_USER is a superuser).
func DSN(t testing.TB, name string) string {
	t.Helper()
	base := os.Getenv(EnvDSN)
	if base == "" {
		t.Skip("set " + EnvDSN + " to run postgres contract tests")
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("pgtest: parse %s: %v", EnvDSN, err)
	}
	db := strings.TrimPrefix(u.Path, "/") + "_" + name

	// Wait for the server: CI's postgres service container starts alongside
	// the job, and the first package to run can get there before it accepts
	// connections (pipeline #2660: "connection refused" at 0.00s).
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	var conn *pgx.Conn
	for {
		conn, err = pgx.Connect(ctx, base)
		if err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("pgtest: connect (waited for the server): %v", err)
		case <-time.After(time.Second):
		}
	}
	defer func() { _ = conn.Close(context.Background()) }()
	// TEMPLATE template0, and retry 55006: packages create their databases
	// concurrently, and copying the default template1 while another session
	// touches it fails with "source database template1 is being accessed by
	// other users" (MR !10, pipeline #2691). template0 accepts no connections.
	create := "CREATE DATABASE " + pgx.Identifier{db}.Sanitize() + " TEMPLATE template0"
	for {
		_, err = conn.Exec(ctx, create)
		var pgErr *pgconn.PgError
		switch {
		case err == nil:
		case errors.As(err, &pgErr) && pgErr.Code == "42P04":
			// duplicate_database: an earlier test in this package made it.
		case errors.As(err, &pgErr) && pgErr.Code == "55006":
			select {
			case <-ctx.Done():
				t.Fatalf("pgtest: create database %s: %v", db, err)
			case <-time.After(200 * time.Millisecond):
			}
			continue
		default:
			t.Fatalf("pgtest: create database %s: %v", db, err)
		}
		break
	}
	u.Path = "/" + db
	return u.String()
}

// LogActivity logs what else is running in the test database and who blocks
// whom. Call it when a setup statement times out: a lock wait is otherwise a
// bare "context deadline exceeded" that names nobody (nagus-0wj).
func LogActivity(t testing.TB, dsn string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Logf("pgtest: activity: connect: %v", err)
		return
	}
	defer func() { _ = conn.Close(context.Background()) }()
	rows, err := conn.Query(ctx, `
		SELECT pid, state, coalesce(wait_event_type, ''), coalesce(wait_event, ''),
		       pg_blocking_pids(pid)::text, left(query, 120)
		FROM pg_stat_activity
		WHERE datname = current_database() AND pid <> pg_backend_pid()`)
	if err != nil {
		t.Logf("pgtest: activity: %v", err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var pid int32
		var state, waitType, wait, blockers, query string
		if err := rows.Scan(&pid, &state, &waitType, &wait, &blockers, &query); err != nil {
			t.Logf("pgtest: activity scan: %v", err)
			return
		}
		t.Logf("pgtest: pid=%d state=%s wait=%s/%s blocked_by=%s query=%q", pid, state, waitType, wait, blockers, query)
	}
}

// Setup budgets. CI's amd64 node is sometimes IO-saturated; a fixed 30s
// deadline around New (the whole schema setup) then failed on a main pipeline
// whose tree had passed its MR pipeline (nagus-63t, pipeline #5195). Setup has
// no latency requirement of its own, so it gets the test's whole budget, minus
// a margin that lets it fail with a message (and LogActivity) before go test
// panics the binary.
const (
	// DeadlineMargin is kept back from t.Deadline() for reporting.
	DeadlineMargin = 30 * time.Second
	// FallbackBudget applies when the test binary has no deadline
	// (go test -timeout 0).
	FallbackBudget = 10 * time.Minute
)

// deadliner is the part of *testing.T that Context needs (testing.TB does not
// declare Deadline).
type deadliner interface {
	Deadline() (time.Time, bool)
}

// Context returns a context for Postgres test setup and statements that bounds
// only a hung test, not a slow machine: it ends DeadlineMargin before the
// test's deadline, or after FallbackBudget when there is none. Use a fixed
// timeout only where an assertion is about latency, and say why next to it.
func Context(t deadliner) (context.Context, context.CancelFunc) {
	return contextUntil(t, time.Now())
}

func contextUntil(t deadliner, now time.Time) (context.Context, context.CancelFunc) {
	end := now.Add(FallbackBudget)
	if d, ok := t.Deadline(); ok {
		end = d.Add(-DeadlineMargin)
		// A deadline closer than the margin still gets a little time rather
		// than an already-expired context.
		if minEnd := now.Add(DeadlineMargin / 2); end.Before(minEnd) {
			end = minEnd
		}
	}
	return context.WithDeadline(context.Background(), end)
}
