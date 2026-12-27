package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"syscall"
	"testing"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"modernc.org/sqlite"
)

func (s *SQLiteStore) CheckDatabaseConnection(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

// CloseDatabasePoolForTesting simulates loss of SQL without shutting down
// the store's workers or releasing installed workspace metadata.
func (s *SQLiteStore) CloseDatabasePoolForTesting() error {
	if !testing.Testing() {
		return errors.New("closing the live database pool requires a test")
	}
	return s.db.closePools()
}

// IsDatabaseError reports an error that came from the database or its driver
// (a MySQL, Postgres or SQLite error, a lost connection, a finished
// transaction), however deeply the store wrapped it with %w. Its text names
// tables, columns and SQL states, so callers log it and show a generic
// message instead of passing it to a client or an agent model.
func IsDatabaseError(err error) bool {
	if err == nil {
		return false
	}
	var mysqlErr *mysql.MySQLError
	var pgErr *pgconn.PgError
	var sqliteErr *sqlite.Error
	switch {
	case errors.As(err, &mysqlErr), errors.As(err, &pgErr), errors.As(err, &sqliteErr):
		return true
	case IsDatabaseConnectionError(err), errors.Is(err, sql.ErrTxDone):
		return true
	}
	return false
}

// ErrCommitOutcomeUnknown marks a write whose COMMIT failed without
// confirmation that the database rolled it back.
var ErrCommitOutcomeUnknown = errors.New("commit outcome unknown")

// Keep the driver's text and cause. A failed local installation follows a
// confirmed commit, so it must stay distinct from a lost commit reply.
type commitFailure struct {
	error
	unknown bool
}

func (e *commitFailure) Unwrap() error        { return e.error }
func (e *commitFailure) Is(target error) bool { return e.unknown && target == ErrCommitOutcomeUnknown }

func afterCommitError(err error) error {
	if err == nil || MayHaveCommitted(err) {
		return err
	}
	return &commitFailure{error: err}
}

// MayHaveCommitted reports whether a failed write can already be durable.
func MayHaveCommitted(err error) bool {
	if err == nil {
		return false
	}
	var failure *commitFailure
	return errors.Is(err, ErrCommitOutcomeUnknown) || errors.As(err, &failure)
}

// ErrDatabaseWriteBusy means a database lock conflict prevented a mutation
// from committing. Callers can retry the entire operation.
var ErrDatabaseWriteBusy = errors.New("database write is busy")

var errCommitLockConflict = errors.New("database lock conflict at commit")

// DatabaseWriteContended identifies the busy response for lock conflicts.
// A direct SQLite statement can report the refusal without an attempt loop.
func DatabaseWriteContended(err error) bool {
	return errors.Is(err, ErrDatabaseWriteBusy) || errors.Is(err, errCommitLockConflict) || sqliteLockWait(err)
}

// IsDatabaseLockConflict recognizes a driver refusal from a writer without
// an attempt loop. It does not establish the outcome of earlier writes.
func IsDatabaseLockConflict(err error) bool {
	return databaseDeadlock(err) || databaseLockWait(err)
}

// ErrDatabaseUnavailable marks a connection failure or deadline in a
// pre-write read. Only callers that know that nothing was committed wrap it.
var ErrDatabaseUnavailable = errors.New("database temporarily unavailable")

// PreWriteDatabaseError marks retryable SQL read errors before a write starts.
func PreWriteDatabaseError(err error) error {
	if MayHaveCommitted(err) || errors.Is(err, ErrDatabaseUnavailable) || (!errors.Is(err, context.DeadlineExceeded) && !IsDatabaseConnectionError(err)) {
		return err
	}
	return errors.Join(ErrDatabaseUnavailable, err)
}

// beforeCommitReadError marks a read inside a write that exceeded only its own
// limit. COMMIT was not sent and the caller rolls back, so the write can safely
// be repeated. Every other error keeps its meaning.
func beforeCommitReadError(ctx context.Context, err error) error {
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return PreWriteDatabaseError(err)
	}
	return err
}

// IsDatabaseConnectionError recognizes typed transport and connection-limit
// errors. A connection failure by itself says nothing about a write's outcome.
func IsDatabaseConnectionError(err error) bool {
	return databaseConnectionCode(err) != ""
}

func databaseConnectionCode(err error) string {
	if err == nil {
		return ""
	}
	var mysqlErr *mysql.MySQLError
	var pgErr *pgconn.PgError
	var pgConnectErr *pgconn.ConnectError
	var networkErr *net.OpError
	switch {
	case errors.Is(err, driver.ErrBadConn):
		return "bad_connection"
	case errors.Is(err, mysql.ErrInvalidConn):
		return "mysql_invalid_connection"
	case errors.Is(err, sql.ErrConnDone), errors.Is(err, pgconn.ErrConnClosed):
		return "closed_connection"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection_refused"
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE), errors.Is(err, io.EOF),
		errors.As(err, &networkErr) && errors.Is(networkErr, io.ErrUnexpectedEOF):
		return "connection_lost"
	case pgconn.Timeout(err), errors.As(err, &networkErr) && networkErr.Timeout():
		return "connection_timeout"
	case errors.As(err, &mysqlErr):
		// Connection limit, shutdown, aborted or interrupted network
		// reads and writes, killed connection and client disconnects.
		switch mysqlErr.Number {
		case 1040, 1053, 1152, 1158, 1159, 1160, 1161, 1927, 2006, 2013:
			return "mysql_" + strconv.Itoa(int(mysqlErr.Number))
		}
	case errors.As(err, &pgErr):
		switch pgErr.Code {
		case "08000", "08001", "08003", "08004", "08006", "08007", "08P01", "53300", "57P01", "57P02", "57P03":
			return "postgres_" + pgErr.Code
		}
		// ConnectError can wrap a server rejection such as invalid credentials.
		return ""
	case errors.As(err, &pgConnectErr):
		return "postgres_connect"
	case databasePoolClosed(err):
		return "closed_connection"
	}
	return ""
}

// databaseContextError reports the end of ctx for a database error that it
// caused. database/sql rolls a transaction back as soon as its context ends,
// so the next statement can fail with that rollback instead of the reason.
func databaseContextError(ctx context.Context, err error) error {
	if ended := ctx.Err(); ended != nil && !errors.Is(err, ended) && (IsDatabaseError(err) || databaseErrorText(err, "sql: statement is closed")) {
		return errors.Join(ended, err)
	}
	return err
}

// database/sql does not export the sentinel it returns after DB.Close.
func databasePoolClosed(err error) bool {
	return databaseErrorText(err, "sql: database is closed")
}

func databaseErrorText(err error, text string) bool {
	switch err := err.(type) {
	case nil:
		return false
	case interface{ Unwrap() []error }:
		for _, cause := range err.Unwrap() {
			if databaseErrorText(cause, text) {
				return true
			}
		}
		return false
	case interface{ Unwrap() error }:
		return databaseErrorText(err.Unwrap(), text)
	default:
		return err.Error() == text
	}
}

// DatabaseErrorCode returns a diagnostic code without SQL text, parameter
// values, hostnames or error messages.
func DatabaseErrorCode(err error) string {
	if code := databaseConnectionCode(err); code != "" {
		return code
	}
	var mysqlErr *mysql.MySQLError
	var pgErr *pgconn.PgError
	var sqliteErr *sqlite.Error
	switch {
	case errors.As(err, &mysqlErr):
		return "mysql_" + strconv.Itoa(int(mysqlErr.Number))
	case errors.As(err, &pgErr):
		if len(pgErr.Code) == 5 {
			for _, c := range pgErr.Code {
				if (c < '0' || c > '9') && (c < 'A' || c > 'Z') {
					return "postgres_error"
				}
			}
			return "postgres_" + pgErr.Code
		}
		return "postgres_error"
	case errors.As(err, &sqliteErr):
		return "sqlite_" + strconv.Itoa(sqliteErr.Code())
	case errors.Is(err, sql.ErrTxDone):
		return "transaction_ended"
	case errors.Is(err, sql.ErrNoRows):
		return "no_rows"
	default:
		return ""
	}
}

// databaseLockWait matches server replies that explicitly refuse a lock,
// excluding connection failures and client-side commit timeouts.
func databaseLockWait(err error) bool {
	if MayHaveCommitted(err) {
		return false
	}
	var mysqlErr *mysql.MySQLError
	var pgErr *pgconn.PgError
	switch {
	case errors.As(err, &mysqlErr):
		return mysqlErr.Number == 1205
	case errors.As(err, &pgErr):
		return pgErr.Code == "55P03"
	}
	return sqliteLockWait(err)
}

// In WAL mode a read transaction can fail to promote immediately with
// either SQLITE_BUSY or SQLITE_BUSY_SNAPSHOT. Only a fresh snapshot helps.
var errSQLitePromotion = fmt.Errorf("SQLite snapshot promotion: %w", ErrConcurrentWrite)

func (tx *sqlTx) sqliteFirstWriteError(err error) error {
	if err == nil || tx.dialect != "sqlite" || !sqliteBusy(err) || MayHaveCommitted(err) {
		return err
	}
	if !tx.sqliteRead && sqliteLockWait(err) {
		return fmt.Errorf("%w: %w", ErrDatabaseWriteBusy, err)
	}
	return fmt.Errorf("%w: %w", errSQLitePromotion, err)
}

// Plain SQLITE_BUSY on a writer reservation or COMMIT can already have
// consumed the busy timeout. Preserve this even inside a concurrent write.
func sqliteLockWait(err error) bool {
	var sqliteErr *sqlite.Error
	return err != nil && errors.As(err, &sqliteErr) && sqliteErr.Code() == 5 &&
		!errors.Is(err, errSQLitePromotion) && !MayHaveCommitted(err)
}

// sqliteBusy reports SQLite's SQLITE_BUSY (any extended code).
func sqliteBusy(err error) bool {
	var sqliteErr *sqlite.Error
	return errors.As(err, &sqliteErr) && sqliteErr.Code()&0xff == 5
}

// commitRolledBack reports an error of COMMIT with which the database itself
// says that it wrote nothing. A lost connection, a shutdown and every error
// not known to mean that leave the outcome open.
func commitRolledBack(err error) bool {
	if MayHaveCommitted(err) {
		return false
	}
	var mysqlErr *mysql.MySQLError
	var pgErr *pgconn.PgError
	var sqliteErr *sqlite.Error
	switch {
	case errors.As(err, &mysqlErr):
		// A deadlock rolls back the transaction. A lock wait timeout
		// (1205) alone does not confirm a rollback.
		return mysqlErr.Number == 1213 && string(mysqlErr.SQLState[:]) == "40001"
	case errors.As(err, &pgErr):
		if pgErr.SeverityUnlocalized != "ERROR" {
			return false
		}
		switch pgErr.Code {
		case "40001", "40P01", "25P02": // serialization, deadlock, aborted transaction
			return true
		case "23000", "23001", "23502", "23503", "23505", "23514", "23P01": // integrity constraints
			return true
		}
		return false
	case errors.As(err, &sqliteErr):
		// Both codes refuse COMMIT. For SQLITE_BUSY the store discards
		// the writer connection before reporting the refusal.
		return sqliteErr.Code()&0xff == 5 || sqliteErr.Code()&0xff == 19
	}
	return errors.Is(err, pgx.ErrTxCommitRollback)
}

// databaseDeadlock reports a transaction the database rolled back to break a
// lock cycle or a serialization conflict (MySQL 1213, PostgreSQL 40P01 and
// 40001): nothing of it was written, so the whole attempt can run again.
func databaseDeadlock(err error) bool {
	if MayHaveCommitted(err) {
		return false
	}
	var mysqlErr *mysql.MySQLError
	var pgErr *pgconn.PgError
	switch {
	case errors.As(err, &mysqlErr):
		return mysqlErr.Number == 1213
	case errors.As(err, &pgErr):
		return pgErr.Code == "40P01" || pgErr.Code == "40001"
	}
	return false
}
