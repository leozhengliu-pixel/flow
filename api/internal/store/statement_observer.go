package store

import (
	"context"
	"sync/atomic"
)

type sqlTransactionCountKey struct{}
type SQLWriteTransactionKeyForTesting struct{} // Context key for a func(*sql.Tx) on each write attempt.

// WithSQLTransactionCountForTesting counts successful transaction starts
// for this request, including the independent event numbering transaction.
func WithSQLTransactionCountForTesting(ctx context.Context, count *atomic.Int64) context.Context {
	return context.WithValue(ctx, sqlTransactionCountKey{}, count)
}

type sqlStatementObserverKey struct{}

// WithSQLQueryPoolObserverForTesting reports the pool chosen for standalone
// single-row queries. The callback receives no bound values.
func WithSQLQueryPoolObserverForTesting(ctx context.Context, observe func(query string, critical bool)) context.Context {
	return context.WithValue(ctx, sqlStatementObserverKey{}, observe)
}

// WithSQLStatementObserver observes executed statement text without argument
// values. The observer must support concurrent calls if the context is shared.
func WithSQLStatementObserver(ctx context.Context, observe func(string)) context.Context {
	return context.WithValue(ctx, sqlStatementObserverKey{}, observe)
}

// WithSQLStatementArgsObserverForTesting also exposes bound arguments from
// the SQL wrappers. Fixture observers must not mutate arguments or log secrets.
func WithSQLStatementArgsObserverForTesting(ctx context.Context, observe func(string, []any)) context.Context {
	return context.WithValue(ctx, sqlStatementObserverKey{}, observe)
}

func observeSQLStatement(ctx context.Context, query string, args ...any) {
	switch observe := ctx.Value(sqlStatementObserverKey{}).(type) {
	case func(string):
		if observe != nil {
			observe(query)
		}
	case func(string, []any):
		if observe != nil {
			observe(query, args)
		}
	}
}

type sqlWriteBytesObserverKey struct{}

// withSQLWriteBytesObserver observes the bytes (statement text and argument
// values) each statement a transaction executes sends (tests).
func withSQLWriteBytesObserver(ctx context.Context, observe func(int)) context.Context {
	return context.WithValue(ctx, sqlWriteBytesObserverKey{}, observe)
}

func observeSQLWriteBytes(ctx context.Context, bytes int) {
	if observe, ok := ctx.Value(sqlWriteBytesObserverKey{}).(func(int)); ok && observe != nil {
		observe(bytes)
	}
}
