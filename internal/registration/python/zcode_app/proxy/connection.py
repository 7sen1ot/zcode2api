"""Own the HTTP/browser proxy pair and the relay lifetime in one place."""
from contextlib import asynccontextmanager
import os
from dataclasses import dataclass
from typing import Optional
from urllib.parse import unquote, urlsplit


@dataclass
class NetworkConnection:
    browser_proxy: Optional[dict] = None
    requests_proxies: Optional[dict] = None
    egress_ip: str = ""
    shared_egress: bool = True


def _url_connection(url):
    url = url if "://" in url else "http://" + url
    parts = urlsplit(url)
    if not parts.hostname or not parts.port:
        raise ValueError("代理地址需要协议、主机和端口")
    host = f"[{parts.hostname}]" if ":" in parts.hostname else parts.hostname
    browser = {"server": f"{parts.scheme}://{host}:{parts.port}"}
    if parts.username:
        browser.update(username=unquote(parts.username), password=unquote(parts.password or ""))
    return NetworkConnection(browser, {"http": url, "https": url})


@asynccontextmanager
async def connect(settings):
    relay = None
    connection = NetworkConnection()
    try:
        try:
            if settings.network == "url":
                connection = _url_connection(settings.proxy_url)
                import requests
                try:
                    response = requests.get("https://ipinfo.io/json", proxies=connection.requests_proxies, timeout=25)
                    response.raise_for_status()
                    connection.egress_ip = response.json().get("ip") or ""
                except requests.HTTPError as exc:
                    status = exc.response.status_code if exc.response is not None else "未知"
                    print(f"出口探测服务返回 HTTP {status}，未取得出口 IP；继续使用已配置代理")
                except Exception as exc:
                    print(f"代理出口探测失败: {type(exc).__name__}；继续使用已配置代理")
            elif settings.network in ("provider", "pool"):
                if settings.network == "pool":
                    from . import pool as backend
                else:
                    from . import provider as backend
                selected, info = backend.ready_session()
                if selected is None or not (info or {}).get("ok"):
                    raise RuntimeError("代理不可用: " + str((info or {}).get("error")))
                connection.shared_egress = settings.network == "pool" and os.environ.get("ZCODE2API_REGISTRATION_SHARED_EGRESS") == "1"
                connection.requests_proxies = selected["requests"]
                connection.egress_ip = info.get("ip") or ""
                if selected.get("needs_relay"):
                    from .relay import Relay
                    relay = Relay(selected)
                    await relay.start()
                    connection.browser_proxy = relay.playwright_proxy()
                else:
                    connection.browser_proxy = selected["playwright"]
        except Exception:
            if os.environ.get("ZAI_ALLOW_DIRECT") != "1":
                raise
            print("代理初始化失败，按 ZAI_ALLOW_DIRECT=1 配置使用本机出口")
            connection = NetworkConnection()
        yield connection
    finally:
        if relay is not None:
            await relay.stop()
