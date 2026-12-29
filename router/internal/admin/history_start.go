package admin

import "strings"

// Usage, timings and the request log are kept under the name of the user or
// team they belong to, and outlive it. When a name is used again, the new
// holder must not see what the old one did, so history_start records where
// theirs begins. People who may see everyone's figures still see all of it.
//
// at is in Unix milliseconds, for the request log. bucket is for the hourly
// tables: when the old holder was active, or deleted, within the hour the name
// is taken again, their figures share that hour's row, so the new holder's
// begin with the next one.
//
// Triggers keep it, so that every way of adding or deleting an account is
// covered. A name with no row, which is nearly all of them, has no limit.
var historyStartSchema = `
	CREATE TABLE IF NOT EXISTS history_start (
		owner  TEXT PRIMARY KEY, -- as recorded with usage: a username, or team:<id>
		at     INTEGER NOT NULL,
		bucket TEXT NOT NULL
	);` + historyTriggers("users", "username", "") + historyTriggers("teams", "id", "team:")

func historyTriggers(table, column, prefix string) string {
	return strings.NewReplacer(
		"$table", table,
		"$old", "'"+prefix+"' || OLD."+column,
		"$new", "'"+prefix+"' || NEW."+column,
		"$at", "CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)",
		"$hour", "strftime('%Y-%m-%dT%H:00:00Z', 'now')",
		"$next", "strftime('%Y-%m-%dT%H:00:00Z', 'now', '+1 hour')",
	).Replace(`
	CREATE TRIGGER IF NOT EXISTS history_$table_gone AFTER DELETE ON $table BEGIN
		INSERT OR REPLACE INTO history_start (owner, at, bucket) VALUES ($old, $at, $next);
	END;
	CREATE TRIGGER IF NOT EXISTS history_$table_new AFTER INSERT ON $table
	WHEN EXISTS (SELECT 1 FROM history_start WHERE owner = $new)
		OR EXISTS (SELECT 1 FROM usage_hourly WHERE owner = $new)
		OR EXISTS (SELECT 1 FROM perf_hourly WHERE owner = $new)
		OR EXISTS (SELECT 1 FROM request_log WHERE owner = $new)
	BEGIN
		INSERT OR REPLACE INTO history_start (owner, at, bucket) VALUES ($new, $at,
			CASE WHEN EXISTS (SELECT 1 FROM history_start WHERE owner = $new AND bucket > $hour)
				OR EXISTS (SELECT 1 FROM usage_hourly WHERE owner = $new AND bucket >= $hour)
				OR EXISTS (SELECT 1 FROM perf_hourly WHERE owner = $new AND bucket >= $hour)
			THEN $next ELSE $hour END);
	END;`)
}

// ownerClause narrows a query over recorded history to a set of owners, and to
// what each did since taking its name. nil means every owner and all of it; an
// empty non-nil set matches nothing, so a viewer entitled to no one's data sees
// none rather than everyone's.
//
// ownerCol and timeCol are the query's columns, and startCol the history_start
// column timeCol is compared with.
func ownerClause(q string, args []any, ownerCol, timeCol, startCol string, owners []string) (string, []any) {
	if owners == nil {
		return q, args
	}
	if len(owners) == 0 {
		return q + " AND 0", args
	}
	q += " AND " + ownerCol + " IN (?" + strings.Repeat(", ?", len(owners)-1) + ")"
	for _, o := range owners {
		args = append(args, o)
	}
	// One lookup per owner, not one per row.
	since := "(" + ownerCol + " = ? AND " + timeCol + " >= COALESCE((SELECT " + startCol + " FROM history_start WHERE owner = ?), " + timeCol + "))"
	q += " AND (" + since + strings.Repeat(" OR "+since, len(owners)-1) + ")"
	for _, o := range owners {
		args = append(args, o, o)
	}
	return q, args
}

// forget drops what an owner and its keys have used, for a name taken again:
// the new holder's budget is not spent by the old one.
func (l *ledger) forget(owner string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	keys := keyUsageSubject(owner, "")
	for _, subjects := range l.periods {
		for subject := range subjects {
			if subject == ownerSubject(owner) || strings.HasPrefix(subject, keys) {
				delete(subjects, subject)
			}
		}
	}
}
