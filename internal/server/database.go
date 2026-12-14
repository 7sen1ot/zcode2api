package server

import (
	"context"
	"net/http"
	"time"

	"zcode2api/internal/fault"
	"zcode2api/internal/shared"
	"zcode2api/internal/storage"
)

func gatewayStorageUnavailable(message string) *fault.Failure {
	return &fault.Failure{Kind: "exhausted", Code: "gateway_storage_unavailable", Message: message, RetryAfter: time.Second, LocalOnly: true}
}

// Decisions must distinguish a missing row from a failed or partial read.
func (a *App) queryRows(ctx context.Context, q string, args ...any) ([]any, error) {
	rows, err := storage.QueryContext(ctx, a.db, q, args...)
	if err == nil {
		return rows, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	a.log.Printf("database query: %v", err)
	return nil, &fault.Failure{Status: http.StatusServiceUnavailable, Kind: "storage", Code: "database_read_failed", Message: "暂时无法读取本地数据，请稍后重试", LocalOnly: true, Retryable: true}
}

func (a *App) queryRow(ctx context.Context, q string, args ...any) (shared.M, error) {
	rows, err := a.queryRows(ctx, q, args...)
	return firstRow(rows), err
}

// Best-effort reads for display and diagnostics only.
func (a *App) rowsContext(ctx context.Context, q string, args ...any) []any {
	rows, _ := a.queryRows(ctx, q, args...)
	return rows
}

func firstRow(v []any) shared.M {
	if len(v) > 0 {
		return shared.Obj(v[0])
	}
	return nil
}

func (a *App) exec(q string, args ...any) error {
	_, e := a.db.Exec(q, args...)
	if e != nil {
		a.log.Printf("database write: %v", e)
	}
	return e
}

const upsertSettingSQL = "INSERT INTO settings(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v WHERE settings.v IS NOT excluded.v"

func (a *App) setSetting(k string, v any) error {
	return a.exec(upsertSettingSQL, k, shared.JSON(v))
}
