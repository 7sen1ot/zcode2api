"""Bounded in-memory static-resource cache; never writes browser assets to disk."""
import asyncio
from collections import OrderedDict
import os

SKIP_TYPES = {"document", "xhr", "fetch", "websocket", "eventsource", "other"}
MAX_BYTES = 12 * 1024 * 1024
MAX_CACHE_BYTES = 24 * 1024 * 1024
STRIP_HEADERS = {"content-encoding", "content-length", "transfer-encoding",
                 "connection", "content-security-policy",
                 "content-security-policy-report-only", "set-cookie"}
_cache = OrderedDict()
_cache_bytes = 0
_stats = {"hit": 0, "miss": 0, "bytes_saved": 0, "captured": 0}


def enabled():
    return os.environ.get("ZAI_MIRROR", "1") != "0"


def stats():
    return dict(_stats)


async def _capture(response):
    global _cache_bytes
    try:
        request = response.request
        if request.method != "GET" or request.resource_type in SKIP_TYPES or response.status != 200:
            return
        if request.url in _cache:
            return
        body = await response.body()
        if not body or len(body) > MAX_BYTES:
            return
        headers = {key: value for key, value in (await response.all_headers()).items()
                   if key.lower() not in STRIP_HEADERS}
        # Recheck after awaits: another response may have populated the same URL.
        if request.url in _cache:
            return
        while _cache and _cache_bytes + len(body) > MAX_CACHE_BYTES:
            _, (_, removed) = _cache.popitem(last=False)
            _cache_bytes -= len(removed)
        _cache[request.url] = ({"status": response.status, "headers": headers}, body)
        _cache_bytes += len(body)
        _stats["captured"] += 1
    except Exception:
        pass


async def install(context):
    if not enabled():
        return
    pending = set()

    async def handler(route):
        request = route.request
        if request.method != "GET" or request.resource_type in SKIP_TYPES:
            return await route.continue_()
        cached = _cache.get(request.url)
        if cached is not None:
            _cache.move_to_end(request.url)
            meta, body = cached
            _stats["hit"] += 1
            _stats["bytes_saved"] += len(body)
            try:
                return await route.fulfill(status=meta["status"], headers=meta["headers"], body=body)
            except Exception:
                return await route.continue_()
        _stats["miss"] += 1
        return await route.continue_()

    def capture(response):
        task = asyncio.create_task(_capture(response))
        pending.add(task)
        task.add_done_callback(pending.discard)

    def close(*_):
        for task in tuple(pending):
            task.cancel()

    await context.route("**/*", handler)
    context.on("response", capture)
    context.on("close", close)


def size():
    return len(_cache), _cache_bytes
