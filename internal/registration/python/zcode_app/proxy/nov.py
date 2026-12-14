"""Novproxy HTTP sessions share one sticky exit IP across browser and API calls.

The username encodes region, sid and TTL; mainland-China client egress is rejected.
"""

import os
import random

import string

# Use the first configured entry; endpoint probing is not part of signup.
ENDPOINTS = [e.strip() for e in os.environ.get(
    "NOV_HOSTS",
    "us.novproxy.io:1000,us.novproxy.io:443,hk.novproxy.io:1000,hk.novproxy.io:443"
).split(",") if e.strip()]
HOST, PORT = ENDPOINTS[0].rsplit(":", 1)
PORT = int(PORT)
USER = os.environ.get("NOV_USER", "")
PASSWORD = os.environ.get("NOV_PASS", "")
REGION = os.environ.get("NOV_REGION", "Rand")
TTL = os.environ.get("NOV_TTL", "5")
SID_LEN = 8


def new_sid(length=SID_LEN):
    alphabet = string.ascii_letters + string.digits
    return "".join(random.choice(alphabet) for _ in range(length))


def session(sid=None, region=REGION, ttl=TTL):
    """Build one session: same username/password for browser and API calls."""
    sid = sid or new_sid()
    username = f"{USER}-region-{region}-sid-{sid}-t-{ttl}"
    from urllib.parse import quote

    auth = f"{quote(username, safe='')}:{quote(PASSWORD, safe='')}"
    server = f"http://{HOST}:{PORT}"
    return {
        "kind": "http",
        "needs_relay": False,          # Chromium 原生支持 HTTP 代理认证
        "host": HOST,
        "port": PORT,
        "hostport": f"{HOST}:{PORT}",
        "username": username,
        "password": PASSWORD,
        "sid": sid,
        "region": region,
        "label": f"novproxy {region} sid={sid}",
        "playwright": {"server": server, "username": username, "password": PASSWORD},
        "requests": {"http": f"http://{auth}@{HOST}:{PORT}",
                     "https": f"http://{auth}@{HOST}:{PORT}"},
    }


def probe(px, timeout=40):
    import requests

    try:
        resp = requests.get("https://ipinfo.io/json", proxies=px["requests"],
                            timeout=timeout)
        data = resp.json()
        return {"ok": True, "ip": data.get("ip"), "country": data.get("country"),
                "city": data.get("city"), "org": (data.get("org") or "")[:40]}
    except Exception as exc:  # noqa: BLE001
        reason = str(exc)
        if "403" in reason or "forbidden" in reason.lower():
            reason = "403 forbidden（服务商不服务当前客户端所在地区，需要境外出口）"
        return {"ok": False, "error": reason[:170]}
