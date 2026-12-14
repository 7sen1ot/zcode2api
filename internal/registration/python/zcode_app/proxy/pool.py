"""Use the proxy selected and leased by this project's Go task manager."""
import os

import requests


def ready_session(tries=3):
    from .connection import _url_connection
    url = os.environ.get("ZCODE2API_REGISTRATION_PROXY", "").strip()
    if not url:
        return None, {"ok": False, "error": "请通过本项目注册接口指定 network=pool，并启用出站代理"}
    connection = _url_connection(url)
    for _ in range(max(1, tries)):
        try:
            response = requests.get("https://api.ipify.org?format=json",
                                    proxies=connection.requests_proxies, timeout=12)
            response.raise_for_status()
            address = response.json().get("ip", "")
            if address:
                return ({"requests": connection.requests_proxies,
                         "playwright": connection.browser_proxy, "needs_relay": False},
                        {"ok": True, "ip": address})
        except Exception:
            pass
    return None, {"ok": False, "error": "本项目分配的代理无法取得出口 IP"}
