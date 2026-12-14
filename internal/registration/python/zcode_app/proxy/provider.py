"""Select nov (HTTP, default) or kdl (SOCKS5 with a local relay) via PROXY_PROVIDER."""

import os
import time


def _mod():
    selected = os.environ.get("PROXY_PROVIDER", "nov").strip().lower()
    if selected not in ("kdl", "nov"):
        raise ValueError("未知代理后端: " + selected)
    if selected == "kdl":
        from . import kdl
        return kdl
    from . import nov
    return nov


def ready_session(tries=3, **kw):
    """A session that actually reaches the internet; bad channels get retried."""
    mod = _mod()
    last = None
    for _ in range(tries):
        px = mod.session(**kw)
        info = mod.probe(px)
        if info.get("ok"):
            return px, info
        last = info
        print(f"  通道 {px['sid']} 不可用: {info.get('error')}")
        time.sleep(3)
    return None, last
