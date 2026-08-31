package webui

import (
	"context"
	"net/http"
	"time"
)

// clickHouseQueryTimeout bounds a single ClickHouse-backed HTTP handler so a
// slow, remote or unreachable CLICKHOUSE_DSN fails fast instead of stalling the
// server response thread (issue #1018).
//
// This is a client-side deadline: it unblocks agentloop's response thread
// promptly. It does not by itself cancel the query server-side unless the
// ClickHouse driver/DSN is configured to (max_execution_time /
// cancel_http_readonly_queries_on_client_close) — that stays with the
// operator-provided DSN.
//
// It is a var, not a const, only so tests can shrink it; nothing at runtime
// reassigns it.
var clickHouseQueryTimeout = 5 * time.Second

// exploreQueryTimeout is deliberately looser than clickHouseQueryTimeout: the
// /explore workbench runs arbitrary, potentially heavy read-only SQL a user
// typed on purpose, so a few-second ceiling would kill legitimate exploratory
// queries. The DSN's server-side settings profile is what actually caps
// per-query cost; this is a backstop against a hung connection.
var exploreQueryTimeout = 30 * time.Second

// withContextTimeout wraps next so its request context carries a deadline. Used
// to bound external handlers (otelhouseview's explore workbench) that expose no
// timeout knob of their own: the deadline is applied before control enters the
// handler, and cancel runs once it returns.
func withContextTimeout(d time.Duration, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), d)
		defer cancel()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}
