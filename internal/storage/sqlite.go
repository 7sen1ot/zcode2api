package storage

import (
	"database/sql"
	_ "embed"
	"path/filepath"

	_ "modernc.org/sqlite"

	"zcode2api/internal/shared"
)

//go:embed schema.sql
var Schema string

func Open(data string) (*sql.DB, error) {
	d, e := sql.Open("sqlite", filepath.Join(data, "zcode2api.db"))
	if e != nil {
		return nil, e
	}
	d.SetMaxOpenConns(1)
	if _, e = d.Exec("PRAGMA journal_mode=WAL; PRAGMA busy_timeout=5000; PRAGMA foreign_keys=ON;" + Schema); e != nil {
		d.Close()
		return nil, e
	}
	for table, cols := range map[string]map[string]string{
		"usage_log":   {"timings": "TEXT", "trace_id": "TEXT", "error_detail": "TEXT", "attempt_usage": "TEXT", "tokens_total": "INTEGER"},
		"claim_log":   {"error_detail": "TEXT"},
		"keys":        {"default_level": "TEXT", "secret_enc": "TEXT", "default_instruction_mode": "TEXT"},
		"oauth_flows": {"poll_interval_sec": "INTEGER NOT NULL DEFAULT 3", "result_json": "TEXT", "updated_at": "INTEGER", "noticed_at": "INTEGER", "upstream_flow_id": "TEXT", "link_subject_hash": "TEXT"},
		"accounts":    {"proxy_url": "TEXT"},
	} {
		rows, e := Query(d, "PRAGMA table_info("+table+")")
		if e != nil {
			d.Close()
			return nil, e
		}
		existing := map[string]bool{}
		for _, r := range rows {
			existing[shared.Str(shared.Obj(r)["name"])] = true
		}
		for c, t := range cols {
			if !existing[c] {
				if _, e = d.Exec("ALTER TABLE " + table + " ADD COLUMN " + c + " " + t); e != nil {
					d.Close()
					return nil, e
				}
			}
		}
	}
	return d, nil
}
