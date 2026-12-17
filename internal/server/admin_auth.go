package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"net/http"
	"strings"
	"time"

	"zcode2api/internal/shared"
)

const adminSessionTTL = 24 * time.Hour

func adminBearer(r *http.Request) string {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return ""
	}
	return strings.TrimSpace(token)
}

func adminSessionToken(r *http.Request) string {
	token := bearer(r)
	if token == "" {
		token = r.URL.Query().Get("token")
	}
	return token
}

// The admin password and master key are loaded only at startup.
func adminCredentialHash(secret, password string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(password))
	return hex.EncodeToString(mac.Sum(nil))
}

func (a *App) newAdminSession(ctx context.Context) (string, int64, error) {
	now, credentialHash := shared.NowMS(), a.adminSessionHash
	if _, err := a.db.ExecContext(ctx, "DELETE FROM admin_sessions WHERE expires_at<=? OR credential_hash<>?", now, credentialHash); err != nil {
		return "", 0, err
	}
	token, expiry := shared.Random(24), now+adminSessionTTL.Milliseconds()
	_, err := a.db.ExecContext(ctx, "INSERT INTO admin_sessions(token_hash,credential_hash,expires_at) VALUES(?,?,?)", shared.Hash(token), credentialHash, expiry)
	if err != nil {
		return "", 0, err
	}
	return token, expiry, nil
}

func (a *App) adminAuth(ctx context.Context, token string) (bool, error) {
	if token == "" {
		return false, nil
	}
	var expiry int64
	err := a.db.QueryRowContext(ctx, "SELECT expires_at FROM admin_sessions WHERE token_hash=? AND credential_hash=?", shared.Hash(token), a.adminSessionHash).Scan(&expiry)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return err == nil && expiry > shared.NowMS(), err
}

func (a *App) password(v any) bool {
	s, ok := v.(string)
	if !ok || s == "" {
		return false
	}
	x, y := shared.Hash(s), shared.Hash(shared.Str(a.configValue("admin_password")))
	return subtle.ConstantTimeCompare([]byte(x), []byte(y)) == 1
}
