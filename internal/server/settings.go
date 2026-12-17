package server

import (
	"maps"
	"reflect"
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
	cfg, clean := settings.ResolveStartupConfig(a.cfg, saved, shared.Obj(legacy))
	if !shared.Truth(values["balance_poll_30s_migrated"]) {
		// Preserve the one-time upgrade of the old five-second default. After
		// this transaction an explicit five-second setting remains untouched.
		if shared.Num(cfg["poll_interval_sec"]) == 5 {
			cfg["poll_interval_sec"], clean["poll_interval_sec"] = settings.DefaultBalancePollInterval, settings.DefaultBalancePollInterval
		}
		if _, err := tx.Exec(upsertSettingSQL, "balance_poll_30s_migrated", "true"); err != nil {
			return err
		}
	}
	if !reflect.DeepEqual(clean, saved) {
		if _, err := tx.Exec(upsertSettingSQL, "config_overrides", shared.JSON(clean)); err != nil {
			return err
		}
	}
	if hasLegacy {
		if _, err := tx.Exec("DELETE FROM settings WHERE k='retry'"); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	a.cfg, a.overrides = cfg, clean
	return nil
}

// Settings are published by replacement. Callers editing a draft must copy
// the branch they intend to change.
func (a *App) config() shared.M {
	a.configMu.RLock()
	defer a.configMu.RUnlock()
	return a.cfg
}

func (a *App) zcodeVersion() string {
	return shared.Str(a.configValue("zcode_app_version"))
}

func (a *App) balanceConfigVersion() uint64 {
	a.configMu.RLock()
	defer a.configMu.RUnlock()
	return a.balanceVersion
}

func (a *App) configValue(path ...string) any {
	var value any = a.config()
	for _, key := range path {
		value = shared.Obj(value)[key]
	}
	return value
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

// Flat option sets contain integer limits from defaults, files and API edits.
// Different Go number types must not restart a running proxy or browser.
func sameOptions(left, right shared.M) bool {
	return maps.EqualFunc(left, right, func(a, b any) bool {
		if n, ok := shared.ExactInteger(a); ok {
			m, ok := shared.ExactInteger(b)
			return ok && n == m
		}
		return reflect.DeepEqual(a, b)
	})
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
	proxyOptions := shared.Obj(next["outbound_proxy"])
	proxyChanged := b["outbound_proxy"] != nil && !sameOptions(proxyOptions, shared.Obj(a.cfg["outbound_proxy"]))
	balanceChanged := proxyChanged || next["zcode_app_version"] != a.cfg["zcode_app_version"]
	captchaChanged := balanceChanged || shared.Obj(b["http"])["captcha"] != nil &&
		!sameOptions(shared.Obj(shared.Obj(next["http"])["captcha"]), shared.Obj(shared.Obj(a.cfg["http"])["captcha"]))
	claimScheduleChanged := next["daily_claim_time"] != a.cfg["daily_claim_time"] || next["daily_claim_enabled"] != a.cfg["daily_claim_enabled"]
	logRetentionChanged := shared.Integer(next["usage_log_retention_days"]) != shared.Integer(a.cfg["usage_log_retention_days"])
	if e := a.setSetting("config_overrides", over); e != nil {
		a.configMu.Unlock()
		return ok, 200, e
	}
	a.cfg, a.overrides = next, over
	if balanceChanged {
		a.balanceVersion++
	}
	var retired *managedProxyRuntime
	if proxyChanged {
		retired = a.configureProxy(proxyOptions, nil)
	}
	a.configMu.Unlock()
	if b["retry"] != nil || b["aliases"] != nil || balanceChanged {
		a.notifyAvailable()
	}
	if b["poll_concurrency"] != nil {
		shared.Wake(a.pollWake)
	}
	if captchaChanged {
		a.resetCaptchaCache()
	}
	if proxyChanged {
		if retired != nil {
			retired.stop()
		}
		a.forgetProxyClients(nil)
		shared.Wake(a.proxyHealthReschedule)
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
