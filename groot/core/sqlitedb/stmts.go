package sqlitedb

import (
	"context"
	"database/sql"
	"sync"
)

// Scanner is what a row scans from: a *sql.Row or *sql.Rows.
type Scanner = interface{ Scan(dest ...any) error }

// Collect returns the function that reads every row of a query with scan
// and closes the rows, for the query's own results:
//
//	return sqlitedb.Collect(scanUser)(db.QueryContext(ctx, `SELECT …`))
//
// The slice is empty, not nil, when there are no rows, so it encodes as [].
func Collect[T any](scan func(Scanner) (T, error)) func(*sql.Rows, error) ([]T, error) {
	return func(rows *sql.Rows, err error) ([]T, error) {
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := []T{}
		for rows.Next() {
			v, err := scan(rows)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, rows.Err()
	}
}

// Stmts keeps one prepared statement per query text, for the queries that
// run on every request. Without it SQLite parses and plans the SQL again
// on each call, which costs more than running a lookup by primary key.
// The zero value is ready; a Stmts serves one *sql.DB and is closed with it.
//
// Outside a transaction only: inside one, use the *sql.Tx as usual.
type Stmts struct {
	m sync.Map // query text → *sql.Stmt
}

func (s *Stmts) stmt(ctx context.Context, db *sql.DB, query string) (*sql.Stmt, error) {
	if st, ok := s.m.Load(query); ok {
		return st.(*sql.Stmt), nil
	}
	st, err := db.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	if prev, loaded := s.m.LoadOrStore(query, st); loaded {
		st.Close()
		return prev.(*sql.Stmt), nil
	}
	return st, nil
}

// Query is db.QueryContext with the statement kept prepared.
func (s *Stmts) Query(ctx context.Context, db *sql.DB, query string, args ...any) (*sql.Rows, error) {
	st, err := s.stmt(ctx, db, query)
	if err != nil {
		return nil, err
	}
	return st.QueryContext(ctx, args...)
}

// QueryRow is db.QueryRowContext with the statement kept prepared. A query
// that fails to prepare runs unprepared, so its error reaches Scan as usual.
func (s *Stmts) QueryRow(ctx context.Context, db *sql.DB, query string, args ...any) *sql.Row {
	st, err := s.stmt(ctx, db, query)
	if err != nil {
		return db.QueryRowContext(ctx, query, args...)
	}
	return st.QueryRowContext(ctx, args...)
}

// Exec is db.ExecContext with the statement kept prepared.
func (s *Stmts) Exec(ctx context.Context, db *sql.DB, query string, args ...any) (sql.Result, error) {
	st, err := s.stmt(ctx, db, query)
	if err != nil {
		return nil, err
	}
	return st.ExecContext(ctx, args...)
}
