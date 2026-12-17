package server

import (
	"context"
	"net/http"
	"sync"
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
	if err != nil {
		return nil, a.databaseReadError(ctx, err)
	}
	return rows, nil
}

func (a *App) databaseReadError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	a.log.Printf("database query: %v", err)
	return &fault.Failure{Status: http.StatusServiceUnavailable, Kind: "storage", Code: "database_read_failed", Message: "暂时无法读取本地数据，请稍后重试", LocalOnly: true, Retryable: true}
}

func (a *App) queryRow(ctx context.Context, q string, args ...any) (shared.M, error) {
	rows, err := a.queryRows(ctx, q, args...)
	return firstRow(rows), err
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

// Cooldown changes take effect in memory under the owning lock. Only scalar
// values cross into this writer. One worker preserves order and drains on Close.
type cooldownWrites struct {
	mu      sync.Mutex
	pending map[string]func()
}

func (a *App) queueCooldownWrite(key, query string, args ...any) {
	if a.db == nil {
		return
	}
	w := &a.cooldownWrites
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pending == nil {
		w.pending = make(map[string]func())
		a.background(func() {
			for {
				w.mu.Lock()
				batch := w.pending
				if len(batch) == 0 {
					w.pending = nil
					w.mu.Unlock()
					return
				}
				w.pending = make(map[string]func())
				w.mu.Unlock()
				for _, write := range batch {
					write()
				}
			}
		})
	}
	w.pending[key] = func() { _ = a.exec(query, args...) }
}
