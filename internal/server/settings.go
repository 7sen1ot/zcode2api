package server

import (
	"strings"

	settings "zcode2api/internal/config"
	wire "zcode2api/internal/protocol"
	"zcode2api/internal/shared"
	"zcode2api/internal/storage"
)

func (a *App) loadConfigOverrides() error {
	tx, err := a.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := storage.Query(tx, "SELECT k,v FROM settings WHERE k IN ('config_overrides','retry','balance_poll_30s_migrated')")
	if err != nil {
		return err
	}
	values := shared.M{}
	for _, value := range rows {
		row := shared.Obj(value)
		values[shared.Str(row["k"])] = shared.Parse(row["v"], nil)
	}
	saved := shared.Obj(values["config_overrides"])
	legacy, hasLegacy := values["retry"]
	migrateBalancePoll := !shared.Truth(values["balance_poll_30s_migrated"])
	cfg, clean := settings.ResolveStartupConfig(a.cfg, saved, shared.Obj(legacy), migrateBalancePoll)
	if encoded := shared.JSON(clean); encoded != shared.JSON(saved) {
		if _, err := tx.Exec(upsertSettingSQL, "config_overrides", encoded); err != nil {
			return err
		}
	}
	if hasLegacy {
		if _, err := tx.Exec("DELETE FROM settings WHERE k='retry'"); err != nil {
			return err
		}
	}
	if migrateBalancePoll {
		if _, err := tx.Exec(upsertSettingSQL, "balance_poll_30s_migrated", "true"); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	a.cfg, a.overrides = cfg, clean
	return nil
}

func (a *App) config(keys ...string) shared.M {
	a.configMu.RLock()
	defer a.configMu.RUnlock()
	if len(keys) == 0 {
		return shared.Clone(a.cfg)
	}
	out := make(shared.M, len(keys))
	for _, key := range keys {
		out[key] = shared.CloneValue(a.cfg[key])
	}
	return out
}

func (a *App) zcodeVersion() string {
	return shared.Str(a.configValue("zcode_app_version"))
}

func (a *App) configValue(path ...string) any {
	a.configMu.RLock()
	defer a.configMu.RUnlock()
	var value any = a.cfg
	for _, key := range path {
		value = shared.Obj(value)[key]
	}
	return shared.CloneValue(value)
}

func (a *App) publicSettings() (any, int, error) {
	a.configMu.RLock()
	out := shared.M{"overrides": a.overrides}
	shared.CopyFields(out, a.cfg, strings.Fields(settings.EditableSettings+" web_port gateway_port")...)
	a.configMu.RUnlock()
	out["inference_driver"] = settings.InferenceDriver
	out["zcode_fingerprint_version"] = wire.ZCodeVersion()
	return out, 200, nil
}

func (a *App) saveSettings(b shared.M) (any, int, error) {
	ok := shared.M{"ok": true}
	if e := settings.ValidateSettings(b); e != nil {
		return adminError(400, e.Error())
	}
	a.configMu.Lock()
	next, over, err := settings.MergeSettingsUpdate(a.cfg, a.overrides, b)
	if err != nil {
		a.configMu.Unlock()
		return adminError(400, err.Error())
	}
	proxyChanged := shared.JSON(next["outbound_proxy"]) != shared.JSON(a.cfg["outbound_proxy"])
	captchaChanged := proxyChanged || next["zcode_app_version"] != a.cfg["zcode_app_version"] || shared.JSON(shared.Obj(next["http"])["captcha"]) != shared.JSON(shared.Obj(a.cfg["http"])["captcha"])
	claimScheduleChanged := shared.JSON(next["daily_claim_time"]) != shared.JSON(a.cfg["daily_claim_time"]) || shared.JSON(next["daily_claim_enabled"]) != shared.JSON(a.cfg["daily_claim_enabled"])
	logRetentionChanged := shared.Integer(next["usage_log_retention_days"]) != shared.Integer(a.cfg["usage_log_retention_days"])
	if e := a.setSetting("config_overrides", over); e != nil {
		a.configMu.Unlock()
		return ok, 200, e
	}
	a.cfg, a.overrides = next, over
	a.configMu.Unlock()
	a.notifyAvailable()
	if b["poll_concurrency"] != nil {
		shared.Wake(a.pollWake)
	}
	if captchaChanged {
		a.resetCaptchaCache()
	}
	if proxyChanged {
		a.resetOutboundProxies()
	}
	if claimScheduleChanged || captchaChanged {
		a.rescheduleClaims()
	}
	if logRetentionChanged {
		shared.Wake(a.usageLogCleanupWake)
	}
	if b["daily_claim_enabled"] != nil || b["daily_claim_time"] != nil {
		schedule, err := a.dailyClaimSchedule()
		if err != nil {
			a.log.Printf("读取自动领卡状态失败: %v", err)
			return adminError(503, "设置已保存，但暂时无法读取自动领卡状态")
		}
		return shared.M{"ok": true, "claim_schedule": schedule}, 200, nil
	}
	return ok, 200, nil
}
