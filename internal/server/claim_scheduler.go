package server

import (
	"context"
	"fmt"
	"strings"
	"time"

	settings "zcode2api/internal/config"
	"zcode2api/internal/shared"
)

var claimTimezone = time.FixedZone("Asia/Shanghai", 8*60*60)

func (a *App) dailyClaimTime() string {
	value := strings.TrimSpace(shared.Str(a.configValue("daily_claim_time")))
	if value == "" {
		return settings.DefaultDailyClaimTime
	}
	h, m := settings.DailyClaimClock(value)
	return fmt.Sprintf("%02d:%02d", h, m)
}

func claimRunRecorded(last shared.M, due time.Time) bool {
	// Older records have only started_at. A later configured time on the same
	// day is a new occurrence, while restarting must not replay the same one.
	return shared.Integer(shared.First(last["scheduled_at"], last["started_at"])) >= due.UnixMilli()
}

func nextDailyClaim(now time.Time, hour, minute int, last shared.M) time.Time {
	local := now.In(claimTimezone)
	next := time.Date(local.Year(), local.Month(), local.Day(), hour, minute, 0, 0, claimTimezone)
	if shared.Integer(last["version"]) == 2 && scheduledClaimOpen(shared.Str(last["status"])) {
		saved := time.UnixMilli(shared.Integer(last["scheduled_at"]))
		if !now.Before(saved) && now.UnixMilli() < shared.Integer(last["retry_deadline"]) && saved.In(claimTimezone).Format("15:04") == fmt.Sprintf("%02d:%02d", hour, minute) {
			return saved
		}
	}
	if now.Before(next) {
		previous := next.AddDate(0, 0, -1)
		if now.Before(previous.Add(dailyClaimRecoveryWindow)) && !claimRunRecorded(last, previous) {
			return previous
		}
	}
	// Only versioned, unfinished checkpoints may resume. Legacy runs retain
	// their original no-replay behavior when upgrading.
	resume := shared.Integer(last["version"]) == 2 && shared.Integer(last["scheduled_at"]) == next.UnixMilli() && scheduledClaimOpen(shared.Str(last["status"]))
	if !now.Before(next.Add(dailyClaimRecoveryWindow)) || (claimRunRecorded(last, next) && !resume) {
		next = next.AddDate(0, 0, 1)
	}
	return next
}

func (a *App) dailyClaimSchedule() (shared.M, error) {
	enabled := shared.Truth(a.configValue("daily_claim_enabled"))
	at := a.dailyClaimTime()
	hour, minute := settings.DailyClaimClock(at)
	last, run, err := a.loadScheduledClaims()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	var next, browserWindow any
	if enabled {
		due := nextDailyClaim(now, hour, minute, last)
		browserWindow = shared.M{"start_at": due.Add(-claimBrowserWarmup).UnixMilli(), "end_at": due.Add(dailyClaimRecoveryWindow).UnixMilli(), "idle_seconds": int(claimBrowserIdle.Seconds())}
		if shared.Integer(last["scheduled_at"]) == due.UnixMilli() {
			due = time.UnixMilli(max(due.UnixMilli(), shared.Integer(last["next_retry_at"])))
		}
		next = due.UnixMilli()
	}
	// Reconcile a private copy, including while other accounts are waiting.
	// Only the scheduler may overwrite its checkpoint or change its wake time.
	if run != nil && (scheduledClaimOpen(run.Status) || run.Day == now.In(claimTimezone).Format("2006-01-02") || now.UnixMilli() < run.RetryDeadline || run.Unconfirmed > 0) {
		if err := a.reconcileScheduledClaims(run); err != nil {
			return nil, err
		}
		if now.UnixMilli() >= run.RetryDeadline {
			run.recoverInterrupted(now)
		}
		run.summarize()
		if last["status"] == "interrupted" && run.Pending > 0 {
			run.Status = "interrupted"
		}
		last = shared.Obj(shared.ParseBytes(shared.JSONBytes(run), nil))
	}
	return shared.M{
		"enabled": enabled, "time": at, "timezone": "Asia/Shanghai", "next_run_at": next,
		"last_run": scheduledClaimReport(last), "browser_window": browserWindow,
		"next_retry_at": last["next_retry_at"], "retry_deadline": last["retry_deadline"],
		"pending": last["pending"], "pending_manual": last["pending_manual"],
		"failed": last["failed"], "unconfirmed": shared.Integer(last["unconfirmed"]),
	}, nil
}

func (a *App) scheduledClaimCheckpoint(now time.Time) (shared.M, error) {
	last, run, err := a.loadScheduledClaims()
	if err != nil || run == nil || !scheduledClaimOpen(run.Status) || now.UnixMilli() < run.RetryDeadline {
		return last, err
	}
	if err := a.reconcileScheduledClaims(run); err != nil {
		return nil, err
	}
	run.recoverInterrupted(now)
	if err := a.saveScheduledClaims(run); err != nil {
		return nil, err
	}
	return shared.Obj(shared.ParseBytes(shared.JSONBytes(run), nil)), nil
}

func (a *App) rescheduleClaims() {
	a.mu.Lock()
	cancel := a.claimScheduleCancel
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	shared.Wake(a.claimReschedule)
}

func (a *App) startDailyClaims() {
	a.background(func() {
		defer a.claimBrowserWindow(time.Time{})
		var unavailableUntil, preparedAt time.Time
		for a.ctx.Err() == nil {
			if !shared.Truth(a.configValue("daily_claim_enabled")) {
				preparedAt = time.Time{}
				a.claimBrowserWindow(time.Time{})
				select {
				case <-a.ctx.Done():
					return
				case <-a.claimReschedule:
					continue
				}
			}
			at := a.dailyClaimTime()
			hour, minute := settings.DailyClaimClock(at)
			last, loadErr := a.scheduledClaimCheckpoint(time.Now())
			if loadErr != nil {
				a.log.Printf("自动领卡任务记录读取或核对失败，稍后重试: %v", loadErr)
				select {
				case <-a.ctx.Done():
					return
				case <-a.claimReschedule:
					preparedAt = time.Time{}
				case <-time.After(dailyClaimRecoveryDelay):
				}
				continue
			}
			due := nextDailyClaim(time.Now(), hour, minute, last)
			if time.Now().Before(due.Add(-claimBrowserWarmup)) {
				a.claimBrowserWindow(time.Time{})
			}
			wake := shared.MaxTime(due, unavailableUntil)
			if shared.Integer(last["scheduled_at"]) == due.UnixMilli() {
				wake = shared.MaxTime(wake, time.UnixMilli(shared.Integer(last["next_retry_at"])))
			}
			if !due.Equal(preparedAt) && time.Now().Before(due) && due.Add(-claimBrowserWarmup).Before(wake) {
				wake = due.Add(-claimBrowserWarmup)
			}
			timer := time.NewTimer(time.Until(wake))
			select {
			case <-a.ctx.Done():
				timer.Stop()
				return
			case <-a.claimReschedule:
				timer.Stop()
				preparedAt = time.Time{}
				continue
			case <-timer.C:
			}
			if !a.scheduledClaimEnabled(due) || !time.Now().Before(due.Add(dailyClaimRecoveryWindow)) {
				continue
			}
			ctx, cancel := context.WithCancel(a.ctx)
			a.mu.Lock()
			a.claimScheduleCancel = cancel
			a.mu.Unlock()
			warming := time.Now().Before(due)
			var result shared.M
			var err error
			if warming {
				preparedAt = due
				err = a.prepareScheduledClaimBrowser(ctx, due)
			} else {
				result, err = a.runClaimBatch(ctx, false, due)
			}
			cancel()
			a.mu.Lock()
			a.claimScheduleCancel = nil
			a.mu.Unlock()
			if warming {
				if err != nil && a.ctx.Err() == nil {
					a.log.Printf("自动领卡浏览器预热失败: %v", err)
				}
				continue
			}
			if err == nil && !shared.Truth(result["in_progress"]) && shared.Integer(result["pending"]) == 0 {
				a.claimBrowserWindow(time.Time{})
			}
			if err != nil {
				unavailableUntil = time.Now().Add(dailyClaimRecoveryDelay)
				a.log.Printf("每日 %s 自动领卡执行失败: %v", at, err)
			} else if shared.Truth(result["in_progress"]) {
				unavailableUntil = time.Now().Add(15 * time.Second)
			} else {
				unavailableUntil = time.Time{}
				if !shared.Truth(result["skipped"]) {
					a.log.Printf("每日 %s 自动领卡状态 %v: 检查 %v 个账号，领取 %v 张，失败 %v 项，结果未确认 %d 项，待浏览器验证 %v 项，待恢复 %v 个账号", at, result["status"], result["checked"], result["claimed"], result["failed"], shared.Integer(result["unconfirmed"]), result["pending_manual"], result["pending"])
				}
			}
		}
	})
}
