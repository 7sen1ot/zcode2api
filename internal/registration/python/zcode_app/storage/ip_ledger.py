"""Track signup outcomes per exit IP and refuse exhausted or blocked exits.

ZAI_ALLOW_BURNED=1 overrides the verdict.
"""

import os
import time


import json

from .paths import DATA_DIR, LOGS_DIR
from .files import read_json
from .locking import file_lock

EVENT_LOG = LOGS_DIR / "ip-events.log"
MAX_CONSEC_FAIL = int(os.environ.get("ZAI_IP_FAIL_LIMIT", "3"))
MAX_OK_PER_IP = int(os.environ.get("ZAI_IP_MAX_OK", "14"))


def _load(handle):
    # Existing state remains readable; new state is represented by the event log only.
    legacy = DATA_DIR / "state" / "ip_ledger.json"
    data = read_json(legacy) if legacy.is_file() else {}
    handle.seek(1)
    for line in handle:
        try:
            event = json.loads(line)
        except ValueError:
            continue
        if not isinstance(event, dict) or not event.get("ip"):
            continue
        timestamp = event["t"]
        entry = data.setdefault(event["ip"], {"ok": 0, "fail": 0, "consec_fail": 0,
                                              "events": [], "first": timestamp})
        entry["last"] = timestamp
        entry["events"].append(event)
        entry["events"] = entry["events"][-40:]
        if event["e"] == "ok":
            entry["ok"] += 1
            entry["consec_fail"] = 0
        elif event["e"] == "captcha_fail":
            entry["fail"] += 1
            entry["consec_fail"] += 1
        elif event["e"] == "net_blocked":
            entry["fail"] += 1
            if event.get("hold_seconds"):
                entry["blocked_until"] = timestamp + event["hold_seconds"]
    return data


def record(ip, event, email="", note="", hold_seconds=0):
    if not ip:
        return
    entry = {"ip": ip, "t": time.time(), "e": event,
             "email": email, "note": note[:80], "hold_seconds": hold_seconds}
    with file_lock(EVENT_LOG) as handle:
        handle.seek(0, os.SEEK_END)
        handle.write(("\n" + json.dumps(entry, ensure_ascii=False) + "\n").encode("utf-8"))
        handle.flush()


def state(ip):
    if not ip:
        return {}
    with file_lock(EVENT_LOG) as handle:
        return _load(handle).get(ip, {})


def burned(ip):
    """该 IP 现在还能不能继续用，返回 (是否判死, 原因)。"""
    e = state(ip)
    if not e:
        return False, ""
    until = e.get("blocked_until", 0)
    if until > time.time():
        left = (until - time.time()) / 3600
        return True, f"网络级限流，还剩 {left:.1f} 小时"
    if e.get("consec_fail", 0) >= MAX_CONSEC_FAIL:
        return True, f"滑块已连续失败 {e['consec_fail']} 次"
    if e.get("ok", 0) >= MAX_OK_PER_IP:
        return True, f"该 IP 已出 {e['ok']} 个号，接近上限，建议提前换节点"
    return False, ""
