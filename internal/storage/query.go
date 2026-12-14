package storage

import (
	"context"
	"database/sql"
	"strings"

	"zcode2api/internal/shared"
)

type Executor interface {
	Query(string, ...any) (*sql.Rows, error)
	Exec(string, ...any) (sql.Result, error)
}

func Query(d Executor, q string, args ...any) ([]any, error) {
	return scanRows(d.Query(q, args...))
}

func QueryContext(ctx context.Context, d *sql.DB, q string, args ...any) ([]any, error) {
	return scanRows(d.QueryContext(ctx, q, args...))
}

func scanRows(rows *sql.Rows, e error) ([]any, error) {
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	cols, e := rows.Columns()
	if e != nil {
		return nil, e
	}
	out := []any{}
	v := make([]any, len(cols))
	p := make([]any, len(cols))
	for i := range v {
		p[i] = &v[i]
	}
	for rows.Next() {
		if e = rows.Scan(p...); e != nil {
			return nil, e
		}
		m := make(shared.M, len(cols))
		for i, k := range cols {
			if b, ok := v[i].([]byte); ok {
				v[i] = string(b)
			}
			m[k] = v[i]
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// UpdateFields accepts a table and a space-separated column list from the
// caller's schema constants. Only values from fields are bound as parameters.
func UpdateFields(db Executor, table, id string, fields shared.M, allowed string) (sql.Result, error) {
	sets := []string{}
	args := []any{}
	for k := range strings.FieldsSeq(allowed) {
		v, present := fields[k]
		if !present {
			continue
		}
		switch v.(type) {
		case map[string]any, []any:
			v = shared.JSON(v)
		}
		sets = append(sets, k+"=?")
		args = append(args, v)
	}
	if len(sets) == 0 {
		return nil, nil
	}
	args = append(args, id)
	return db.Exec("UPDATE "+table+" SET "+strings.Join(sets, ",")+" WHERE id=?", args...)
}
