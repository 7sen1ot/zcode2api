"""Kuaidaili sessions pin an exit IP by sid and period.

Use the SOCKS5 port; Chromium authentication requires the local HTTP relay.
The provider rejects mainland-China client egress with 456 CN Client Forbidden.
"""

import json
import os
import random
import string
import urllib.parse
import urllib.request


API_ORDER = "https://fps.kdlapi.com/api/getorderinfo"

SECRET_ID = os.environ.get("KDL_SECRET_ID", "")
SECRET_KEY = os.environ.get("KDL_SECRET_KEY", "")

REGION = os.environ.get("KDL_REGION", "JP")
# Keep one exit IP throughout signup; 0 changes the IP on every request.
PERIOD = int(os.environ.get("KDL_PERIOD", "10"))

_ERR_456 = "456"


def _get_json(url, params):
    query = urllib.parse.urlencode(params)
    with urllib.request.urlopen(f"{url}?{query}", timeout=20) as resp:
        return json.loads(resp.read().decode("utf-8", "ignore"))


_ORDER_CACHE = {}


def order_info(force=False):
    """Order spec: gateway host, socks port, username/password (cached)."""
    if _ORDER_CACHE and not force:
        return _ORDER_CACHE
    data = _get_json(API_ORDER, {"secret_id": SECRET_ID, "signature": SECRET_KEY})
    if data.get("code") != 0:
        raise RuntimeError(f"getorderinfo 失败: {data.get('code')} {data.get('msg')}")
    d = data["data"]
    info = {"host": d.get("proxy_host") or "g722.kdlfps.com",
            "port_http": int(d.get("fps_port") or 18866),
            "port_socks": int(d.get("fps_socks") or 28866),
            "username": d.get("proxy_username") or "",
            "password": d.get("proxy_password") or "",
            "expire": d.get("expire_time")}
    _ORDER_CACHE.update(info)
    return info


def new_sid(length=6):
    """Short random channel id; the docs cap sid at 6 chars."""
    alphabet = string.ascii_lowercase + string.digits
    return "".join(random.choice(alphabet) for _ in range(length))


def session(sid=None, region=REGION, period=PERIOD):
    """One proxy session: a fixed exit IP shared by the browser and API calls."""
    sid = sid or new_sid()
    info = order_info()
    host = info["host"]
    socks_port = info["port_socks"]
    username = f"{info['username']}-region-{region}-period-{period}-sid-{sid}"
    password = info["password"]
    auth = f"{urllib.parse.quote(username, safe='')}:{urllib.parse.quote(password, safe='')}"
    return {
        "host": host,
        "port": socks_port,
        "hostport": f"{host}:{socks_port}",
        "username": username,
        "password": password,
        "sid": sid,
        "region": region,
        "period": period,
        # Chromium 不吃带认证的 SOCKS5，必须由 relay.Relay 转成免认证本地端口
        "needs_relay": True,
        "label": f"快代理 {region} sid={sid}",
        "playwright": {"server": f"socks5://{host}:{socks_port}",
                       "username": username, "password": password},
        "requests": {"http": f"socks5h://{auth}@{host}:{socks_port}",
                     "https": f"socks5h://{auth}@{host}:{socks_port}"},
    }


def probe(px, timeout=45):
    """Egress IP through one session, or a human-readable reason it failed."""
    import requests

    try:
        resp = requests.get("https://ipinfo.io/json", proxies=px["requests"],
                            timeout=timeout)
        data = resp.json()
        return {"ok": True, "ip": data.get("ip"), "country": data.get("country"),
                "city": data.get("city"), "org": (data.get("org") or "")[:40]}
    except Exception as exc:  # noqa: BLE001 - want the raw reason for the log
        reason = str(exc)
        if _ERR_456 in reason:
            reason = "456 CN Client Forbidden — 本机出口在中国大陆，必须先走境外跳板(VPN/VPS)"
        return {"ok": False, "error": reason[:160]}
