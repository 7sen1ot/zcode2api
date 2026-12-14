"""Tempmail.buzz inboxes. Fetch message details because list previews truncate links."""

import json
import time

import requests

from .common import collect_verify_links, load_full_messages, rebuild_verify_link

BASE = "https://tempmail.buzz"


def create_inbox(prefix=None, proxies=None):
    payload = {}
    if prefix:
        payload["prefix"] = prefix
    body = {}
    wait = 5
    for attempt in range(1, 8):          # 突发限流时返回 500，退避重试即可
        try:
            resp = requests.post(f"{BASE}/api/v1/inboxes", json=payload, timeout=25,
                                 proxies=proxies)
            resp.raise_for_status()
            body = resp.json()
        except Exception as exc:  # noqa: BLE001
            print(f"  建箱失败({attempt}/7): {type(exc).__name__} {str(exc)[:60]}，{wait}s 后重试")
            time.sleep(wait)
            wait = min(wait * 2, 40)
            continue
        if body.get("success"):
            break
        print(f"  建箱被拒({attempt}/7): {str(body)[:80]}")
        time.sleep(wait)
        wait = min(wait * 2, 40)
    if not body.get("success"):
        raise RuntimeError(f"建收件箱失败: {str(body)[:120]}")
    d = body["data"]
    return {"address": d["address"], "token": d["token"], "id": d["id"],
            "expires_at": d.get("expiresAt"), "provider": "buzz"}


def list_messages(inbox, limit=10, proxies=None):
    resp = requests.get(f"{BASE}/api/v1/inboxes/{inbox['id']}/messages",
                        params={"limit": limit},
                        headers={"Authorization": f"Bearer {inbox['token']}"},
                        timeout=25, proxies=proxies)
    resp.raise_for_status()
    body = resp.json()
    if not body.get("success"):
        raise RuntimeError(f"读信失败: {body}")
    return body.get("data") or []


def message_detail(inbox, msg_id, proxies=None):
    resp = requests.get(f"{BASE}/api/v1/inboxes/{inbox['id']}/messages/{msg_id}",
                        headers={"Authorization": f"Bearer {inbox['token']}"},
                        timeout=25, proxies=proxies)
    if resp.status_code != 200:
        return {}
    body = resp.json()
    return body.get("data") or (body if isinstance(body, dict) else {})


def _blob(node):
    """把任意结构压成一个可搜索的字符串，并还原常见转义。"""
    raw = json.dumps(node, ensure_ascii=False)
    for bad, good in (("\\u0026", "&"), ("&amp;", "&"), ("\\/", "/"),
                      ("=\\r\\n", ""), ("\\r", ""), ("\\n", ""),
                      ("<wbr>", ""), ("<br>", ""), ("<br/>", ""), ("<br />", "")):
        raw = raw.replace(bad, good)
    return raw


def verify_link(node):
    """Rebuild token/email/username parameters to avoid broken HTML or wrapped URLs."""
    if link := rebuild_verify_link(_blob(node)):
        return link
    found = []
    collect_verify_links(node, found)
    return found[0].replace("…", "") if found else ""


def full_messages(inbox, limit=10, proxies=None):
    return load_full_messages(inbox, list_messages, message_detail, limit, proxies)


def wait_verify_link(inbox, timeout=180, interval=4, proxies=None):
    deadline = time.time() + timeout
    seen = []
    while time.time() < deadline:
        try:
            seen = full_messages(inbox, proxies=proxies)
        except Exception as exc:  # noqa: BLE001
            print("  读信异常:", str(exc)[:60])
            time.sleep(interval)
            continue
        for _header, full in seen:
            link = verify_link(full)
            if link:
                return link, [f for _h, f in seen]
        time.sleep(interval)
    return "", [f for _h, f in seen]
