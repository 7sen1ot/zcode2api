"""Cloudflare temporary email, configured by CFMAIL_BASE_URL, CFMAIL_ADMIN_PASSWORD and CFMAIL_DOMAIN."""

import os

import random
import string
import time

import requests

from .common import load_full_messages, rebuild_verify_link


BASE = os.environ.get("CFMAIL_BASE_URL", "").rstrip("/")
ADMIN = os.environ.get("CFMAIL_ADMIN_PASSWORD", "")
DOMAIN = os.environ.get("CFMAIL_DOMAIN", "")
UA = {"User-Agent": ("Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 "
                     "(KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")}


def _name(prefix=None, n=8):
    prefix = (prefix or "").strip().lower()
    body = "".join(random.choices(string.ascii_lowercase + string.digits, k=n))
    return (prefix[:20] + body)[:24] if prefix else body


def create_inbox(prefix=None, proxies=None):
    name = _name(prefix)
    r = requests.post(f"{BASE}/admin/new_address",
                      headers={"x-admin-auth": ADMIN, **UA},
                      json={"name": name, "domain": DOMAIN},
                      proxies=proxies, timeout=25)
    if r.status_code != 200:
        raise RuntimeError(f"cloudflare 建箱 {r.status_code}: {r.text[:150]}")
    data = r.json()
    addr = (data.get("address") or "").strip()
    jwt = (data.get("jwt") or "").strip()
    if not addr or not jwt:
        raise RuntimeError(f"cloudflare 建箱返回异常: {str(data)[:150]}")
    print(f"  CF 邮箱: {addr}")
    return {"address": addr, "id": str(data.get("address_id") or addr),
            "token": jwt, "provider": "cloudflare", "expires_at": 0}


def _hdr(inbox):
    return {"Authorization": f"Bearer {inbox.get('token', '')}", **UA}


def list_messages(inbox, limit=10, proxies=None):
    r = requests.get(f"{BASE}/api/mails", headers=_hdr(inbox),
                     params={"limit": limit, "offset": 0},
                     proxies=proxies, timeout=25)
    if r.status_code != 200:
        raise RuntimeError(f"cloudflare 收件列表 {r.status_code}: {r.text[:120]}")
    data = r.json() or {}
    return data.get("results") or []


def message_detail(inbox, msg_id, proxies=None):
    r = requests.get(f"{BASE}/api/mails/{msg_id}", headers=_hdr(inbox),
                     proxies=proxies, timeout=25)
    if r.status_code != 200:
        raise RuntimeError(f"cloudflare 取信 {r.status_code}: {r.text[:120]}")
    return r.json() or {}


def full_messages(inbox, limit=10, proxies=None):
    return load_full_messages(inbox, list_messages, message_detail, limit, proxies)


def _decode_text(node):
    """Decode quoted-printable MIME bodies so token=3Dverify-xxx is not truncated."""
    import quopri

    parts = []
    for key in ("raw", "message", "source", "text", "html", "body", "content"):
        val = node.get(key)
        if isinstance(val, str) and val:
            parts.append(val)
        elif isinstance(val, list):
            for item in val:
                if isinstance(item, str):
                    parts.append(item)
                elif isinstance(item, dict):
                    for sub in ("text", "html", "content"):
                        if isinstance(item.get(sub), str):
                            parts.append(item[sub])
    blob = "\n".join(parts)
    for _ in range(2):     # 偶尔套两层
        try:
            decoded = quopri.decodestring(blob.encode("utf-8", "ignore"))
            new = decoded.decode("utf-8", "ignore")
        except Exception:  # noqa: BLE001
            break
        if new == blob:
            break
        blob = new
    return blob.replace("&amp;", "&").replace("=\r\n", "").replace("=\n", "")


def verify_link(node, inbox=None):
    import re

    text = _decode_text(node)
    if link := rebuild_verify_link(text, (inbox or {}).get("address") or ""):
        return link
    found = re.search(r"https?://chat\.z\.ai/auth/verify_email\?[^\s\"'<>)]+", text)
    return found.group(0).strip() if found else ""


def wait_verify_link(inbox, timeout=180, interval=4, proxies=None):
    deadline = time.time() + timeout
    seen = []
    while time.time() < deadline:
        try:
            seen = full_messages(inbox, proxies=proxies)
            for _header, full in seen:
                link = verify_link(full, inbox)
                if link:
                    return link, [f for _h, f in seen]
        except Exception as exc:  # noqa: BLE001
            print("  收件异常:", str(exc)[:70])
        time.sleep(interval)
    return "", [f for _h, f in seen]
