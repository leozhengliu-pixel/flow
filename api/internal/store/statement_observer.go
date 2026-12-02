package store

import "context"

type sqlStatementObserverKey struct{}

// WithSQLStatementObserver observes executed statement text without argument
// values. The observer must support concurrent calls if the context is shared.
func WithSQLStatementObserver(ctx context.Context, observe func(string)) context.Context {
	return context.WithValue(ctx, sqlStatementObserverKey{}, observe)
}

func observeSQLStatement(ctx context.Context, query string) {
	if observe, ok := ctx.Value(sqlStatementObserverKey{}).(func(string)); ok && observe != nil {
		observe(query)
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
