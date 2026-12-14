"""Mail.tm inboxes with persistent accounts and bearer authentication."""

import random
import string
import time

import requests

from .common import collect_verify_links

BASE = "https://api.mail.tm"


def _rand(n=10):
    return "".join(random.choice(string.ascii_lowercase + string.digits) for _ in range(n))


def create_inbox(prefix=None, proxies=None):
    domains = requests.get(f"{BASE}/domains", timeout=25, proxies=proxies).json().get("hydra:member") or []
    domains = [d for d in domains if d.get("isActive", True)]
    if not domains:
        raise RuntimeError("mail.tm 没有可用域名")
    domain = domains[0]["domain"]
    address = f"{prefix or ('zc' + _rand(8))}@{domain}"
    password = _rand(12) + "Aa9"
    resp = requests.post(f"{BASE}/accounts",
                         json={"address": address, "password": password}, timeout=30, proxies=proxies)
    if resp.status_code not in (200, 201):
        raise RuntimeError(f"mail.tm 建号失败 {resp.status_code}: {resp.text[:100]}")
    account = resp.json()
    tok = requests.post(f"{BASE}/token",
                        json={"address": address, "password": password}, timeout=30, proxies=proxies)
    if tok.status_code != 200:
        raise RuntimeError(f"mail.tm 取 token 失败 {tok.status_code}")
    return {"provider": "mail_tm", "address": address, "password": password,
            "token": tok.json()["token"], "id": account.get("id")}


def list_messages(inbox, limit=10, proxies=None):
    resp = requests.get(f"{BASE}/messages", params={"page": 1},
                        headers={"Authorization": f"Bearer {inbox['token']}"}, timeout=25, proxies=proxies)
    resp.raise_for_status()
    body = resp.json()
    return (body.get("hydra:member") or [])[:limit]


def message_text(inbox, msg_id, proxies=None):
    resp = requests.get(f"{BASE}/messages/{msg_id}",
                        headers={"Authorization": f"Bearer {inbox['token']}"}, timeout=25, proxies=proxies)
    resp.raise_for_status()
    data = resp.json()
    parts = list(data.get("html") or []) + [data.get("text") or ""]
    return "\n".join(parts)


def wait_verify_link(inbox, timeout=180, interval=5, proxies=None):
    deadline = time.time() + timeout
    last = []
    while time.time() < deadline:
        try:
            last = list_messages(inbox, proxies=proxies)
        except Exception as exc:  # noqa: BLE001
            print("  读信异常:", str(exc)[:60])
            time.sleep(interval)
            continue
        found = []
        for message in last:
            try:
                collect_verify_links(message_text(inbox, message["id"], proxies=proxies), found)
            except Exception:
                pass
        if found:
            return found[0], last
        time.sleep(interval)
    return "", last
