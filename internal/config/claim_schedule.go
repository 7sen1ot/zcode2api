package config

import (
	"fmt"
	"strconv"
	"strings"
)

const DefaultDailyClaimTime = "19:02"

func parseDailyClaimTime(value string) (int, int, bool) {
	hh, mm, found := strings.Cut(strings.TrimSpace(value), ":")
	h, e1 := strconv.Atoi(hh)
	m, e2 := strconv.Atoi(mm)
	return h, m, found && e1 == nil && e2 == nil && h >= 0 && h <= 23 && m >= 0 && m <= 59
}

func DailyClaimClock(value string) (int, int) {
	h, m, ok := parseDailyClaimTime(value)
	if !ok {
		h, m, _ = parseDailyClaimTime(DefaultDailyClaimTime)
	}
	return h, m
}

func validDailyClaimTime(value string) bool {
	h, m, ok := parseDailyClaimTime(value)
	return ok && fmt.Sprintf("%02d:%02d", h, m) == strings.TrimSpace(value)
}
