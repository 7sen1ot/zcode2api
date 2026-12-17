package account

import (
	"slices"
	"strings"

	"zcode2api/internal/shared"
)

func SecondsMS(v any) any {
	if !shared.Truth(v) {
		return nil
	}
	return shared.Integer(v) * 1000
}

func BalanceData(r shared.M) shared.M { return BalancePayload(shared.Parse(r["last_balance"], nil)) }

func BalancePayload(value any) shared.M {
	d := shared.Obj(value)
	if x, ok := d["data"].(map[string]any); ok {
		return x
	}
	return d
}

// PlanActiveAt uses the caller's clock. A missing end time leaves an active plan open.
func PlanActiveAt(plan shared.M, nowMS int64) bool {
	return shared.Str(plan["status"]) == "active" &&
		(!shared.Truth(plan["ends_at"]) || shared.Integer(plan["ends_at"])*1000 > nowMS)
}

func BucketActiveAt(bucket shared.M, now int64) bool {
	end := shared.Integer(shared.First(bucket["expires_at"], bucket["period_end"]))
	return end <= 0 || end*1000 > now
}

func LiveBalances(data shared.M, now int64) []any {
	return planBalances(data, now, false)
}

// SnapshotBalances retains expired buckets for usage history.
func SnapshotBalances(data shared.M, now int64) []any {
	return planBalances(data, now, true)
}

// Older responses may omit plans or refer to a plan by either identifier.
func planBalances(data shared.M, now int64, includeExpired bool) []any {
	plans := shared.Arr(data["plans"])
	active := map[string]bool{}
	for _, v := range plans {
		p := shared.Obj(v)
		if PlanActiveAt(p, now) {
			active[shared.Str(p["user_plan_id"])] = true
			active[shared.Str(p["plan_id"])] = true
		}
	}
	out := []any{}
	for _, v := range shared.Arr(data["balances"]) {
		b := shared.Obj(v)
		if len(plans) > 0 && shared.Truth(b["user_plan_id"]) && !active[shared.Str(b["user_plan_id"])] {
			continue
		}
		if !includeExpired && !BucketActiveAt(b, now) {
			continue
		}
		out = append(out, b)
	}
	return out
}

// AccountModels returns a non-nil slice so dispatch can cache even an unrestricted account.
func AccountModels(row shared.M) []string {
	capabilities := shared.Arr(shared.Parse(row["capabilities"], nil))
	models := make([]string, len(capabilities))
	for i, name := range capabilities {
		models[i] = shared.Str(name)
	}
	return models
}

// Older buckets advertise a display name instead of explicit model capabilities.
func BucketModels(bucket shared.M) []string {
	var models []string
	for _, capability := range shared.Arr(bucket["capabilities"]) {
		if name, ok := strings.CutPrefix(shared.Str(capability), "model:"); ok && name != "" {
			models = append(models, name)
		}
	}
	if len(models) == 0 {
		if name := shared.Str(bucket["show_name"]); name != "" {
			models = append(models, name)
		}
	}
	return models
}

// An empty model list places no restriction on an account or quota bucket.
func SupportsModel(models []string, model string) bool {
	return len(models) == 0 || slices.ContainsFunc(models, func(name string) bool {
		return strings.EqualFold(name, model)
	})
}

func RemainingForModel(data shared.M, model string, now int64) float64 {
	return RemainingInBuckets(LiveBalances(data, now), model)
}

// Multiple models can share the same set of live buckets for one snapshot.
func RemainingInBuckets(buckets []any, model string) float64 {
	remaining := float64(0)
	for _, value := range buckets {
		bucket := shared.Obj(value)
		if model != "" && !SupportsModel(BucketModels(bucket), model) {
			continue
		}
		remaining += shared.Num(bucket["remaining_units"])
	}
	return remaining
}
