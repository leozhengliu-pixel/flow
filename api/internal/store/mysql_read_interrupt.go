package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// A MySQL server keeps executing a SELECT after its client goes away: it
// notices the closed socket only when it next writes to it, and a statement
// that computes before its first row (an EXISTS or aggregate over a whole
// workspace) writes nothing until it ends. go-sql-driver/mysql discards the
// connection when a statement's context ends, so every request cancelled
// during such a read (a stale snapshot recovery past its 12 s first-byte
// deadline) left one executing statement and its server session behind, and
// a client's retries exhausted max_connections (#330). PostgreSQL's driver
// sends a cancel request and SQLite interrupts the statement in process.
//
// A read-only MySQL transaction therefore tags each of its SELECTs with a
// comment unique to the transaction and, when the statement's context has a
// deadline, a MAX_EXECUTION_TIME hint slightly past it:
//
//   - when the transaction's context ends before the transaction does, the
//     statement still carrying the tag is stopped with KILL QUERY from the
//     control pool, which is separate from the serving pool;
//   - the engine deadline stops a deadline-bound statement even when no
//     control connection can be opened.
//
// Statements authorizationStatement already bounds and interrupts keep their
// own prefix.

// mysqlReadDeadlineGrace keeps the engine deadline behind the context's, so
// the caller sees its context error rather than MySQL's 3024.
const mysqlReadDeadlineGrace = time.Second

// mysqlReadInterruptTimeout bounds one interruption, including opening a
// control connection.
const mysqlReadInterruptTimeout = 2 * time.Second

var (
	mysqlReadTagProcess = func() string {
		var random [6]byte
		_, _ = rand.Read(random[:])
		return hex.EncodeToString(random[:])
	}()
	mysqlReadTagNext atomic.Uint64
	// mysqlReadInterrupted is called after each interruption attempt with the
	// number of statements stopped (tests).
	mysqlReadInterrupted atomic.Pointer[func(tag string, killed int, err error)]
)

// watchMySQLRead tags a read-only MySQL transaction and arms its
// interruption. tx.ctx is the context the transaction began with.
func (tx *sqlTx) watchMySQLRead(options *sql.TxOptions) {
	if tx.dialect != "mysql" || options == nil || !options.ReadOnly || tx.database == nil {
		return
	}
	tx.readTag = "/* flow-read " + mysqlReadTagProcess + "-" + strconv.FormatUint(mysqlReadTagNext.Add(1), 36) + " */"
	if tx.database.authorizationControl == nil || tx.ctx == nil {
		return
	}
	database, tag := tx.database, tx.readTag
	tx.stopReadInterrupt = context.AfterFunc(tx.ctx, func() {
		database.interruptMySQLRead(tag)
	})
}

// endMySQLRead disarms the interruption once the transaction has ended: its
// connection then runs no statement of this transaction.
func (tx *sqlTx) endMySQLRead() {
	if tx.stopReadInterrupt != nil {
		tx.stopReadInterrupt()
	}
}

// mysqlReadSQL tags a SELECT of a watched transaction and bounds it by ctx's
// deadline. Any other statement is returned unchanged.
func (tx *sqlTx) mysqlReadSQL(ctx context.Context, query string) string {
	const verb = "SELECT"
	if tx.readTag == "" || len(query) <= len(verb) || !strings.HasPrefix(query, verb) || !strings.ContainsRune(" \t\r\n", rune(query[len(verb)])) ||
		strings.HasPrefix(query, "SELECT /*+ MAX_EXECUTION_TIME(") {
		return query
	}
	hints, body := "", strings.TrimLeft(query[len(verb):], " \t\r\n")
	if strings.HasPrefix(body, "/*+ ") {
		end := strings.Index(body, "*/")
		if end < 0 {
			return query
		}
		hints, body = strings.TrimSpace(body[len("/*+ "):end]), strings.TrimLeft(body[end+len("*/"):], " ")
	}
	if deadline, ok := ctx.Deadline(); ok {
		limit := max((time.Until(deadline) + mysqlReadDeadlineGrace).Milliseconds(), 1)
		hints = strings.TrimSpace("MAX_EXECUTION_TIME(" + strconv.FormatInt(limit, 10) + ") " + hints)
	}
	var out strings.Builder
	out.Grow(len(query) + len(hints) + len(tx.readTag) + 16)
	out.WriteString("SELECT ")
	if hints != "" {
		out.WriteString("/*+ ")
		out.WriteString(hints)
		out.WriteString(" */ ")
	}
	out.WriteString(tx.readTag)
	out.WriteByte(' ')
	out.WriteString(body)
	return out.String()
}

// interruptMySQLRead stops any statement still running with tag. The tag is
// unique to one transaction, whose statements run on one connection; the
// control query's own text holds the tag too, so its session is excluded.
func (d *sqlDatabase) interruptMySQLRead(tag string) {
	killed, err := d.killMySQLStatements(tag)
	if hook := mysqlReadInterrupted.Load(); hook != nil {
		(*hook)(tag, killed, err)
	}
}

func (d *sqlDatabase) killMySQLStatements(tag string) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), mysqlReadInterruptTimeout)
	defer cancel()
	conn, err := d.authorizationControl.Conn(ctx)
	if err != nil {
		return 0, err // The engine deadline still bounds a deadline-bound statement.
	}
	defer conn.Close()
	rows, err := conn.QueryContext(ctx, `SELECT ID FROM information_schema.PROCESSLIST
		WHERE ID<>CONNECTION_ID() AND COMMAND='Query' AND LOCATE(?,LEFT(INFO,512))>0`, tag)
	if err != nil {
		return 0, err
	}
	var ids []uint64
	for rows.Next() {
		var id uint64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, err
	}
	killed := 0
	for _, id := range ids {
		// The statement may have ended meanwhile (unknown thread 1094).
		if _, err := conn.ExecContext(ctx, "KILL QUERY "+strconv.FormatUint(id, 10)); err == nil {
			killed++
		}
	}
	return killed, nil
}
