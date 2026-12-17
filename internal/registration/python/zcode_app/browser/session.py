"""Use the Node Playwright/browser runtime configured on the Settings page."""
import asyncio
import base64
from contextlib import asynccontextmanager, suppress
import json
import os
from pathlib import Path
import subprocess
import sys
import traceback
from weakref import WeakKeyDictionary

USER_AGENT = ("Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 "
              "(KHTML, like Gecko) Chrome/150.0.0.0 Safari/537.36")


class RegistrationBrowserError(RuntimeError):
    """A shared runtime failure must stop the batch instead of creating mailboxes."""


class RegistrationBridgeError(RuntimeError):
    """Communication with the browser process for one registration failed."""


_SLIDER_BRIDGES = WeakKeyDictionary()
_BRIDGE_TIMEOUT_SECONDS = 30


class _SliderBridge:
    def __init__(self, process):
        self.process = process
        self.lock = asyncio.Lock()
        self.cdp = None

    async def _dispatch(self, page, method, args):
        if method == "evaluate":
            return await page.evaluate(args["expression"], args.get("arg"))
        if method == "front":
            return await page.bring_to_front()
        if method == "move":
            return await page.mouse.move(args["x"], args["y"])
        if method == "down":
            return await page.mouse.down()
        if method == "up":
            return await page.mouse.up()
        if method == "image":
            options = args["options"]
            response = await page.request.get(args["url"], timeout=options["timeout"],
                                             max_redirects=options["maxRedirects"])
            try:
                if not response.ok:
                    return {"ok": False, "body": ""}
                body = await response.body()
                if len(body) > (2 << 20):
                    raise ValueError("Challenge image too large")
                return {"ok": True, "body": base64.b64encode(body).decode("ascii")}
            finally:
                await response.dispose()
        if method == "cdp_open":
            self.cdp = await page.context.new_cdp_session(page)
            return None
        if method == "cdp_send" and self.cdp is not None:
            return await self.cdp.send(args["method"], args["params"])
        if method == "cdp_close" and self.cdp is not None:
            cdp, self.cdp = self.cdp, None
            return await cdp.detach()
        raise ValueError("Unknown slider page operation: " + method)

    async def _solve(self, page):
        request = {"action": "slide", "timeout_ms": _BRIDGE_TIMEOUT_SECONDS * 1000}
        self.process.stdin.write((json.dumps(request) + "\n").encode("utf-8"))
        await self.process.stdin.drain()
        while True:
            line = await self.process.stdout.readline()
            if not line:
                raise EOFError
            message = json.loads(line)
            if "call" not in message:
                if message.get("code") == "browser_bridge_timeout":
                    raise asyncio.TimeoutError
                return message
            reply = {"reply": message["call"]}
            try:
                reply["value"] = await self._dispatch(page, message["method"], message["args"])
            except Exception as exc:
                reply["error"] = str(exc)
            self.process.stdin.write((json.dumps(reply) + "\n").encode("utf-8"))
            await self.process.stdin.drain()

    async def solve(self, page):
        async with self.lock:
            try:
                return await asyncio.wait_for(self._solve(page), timeout=_BRIDGE_TIMEOUT_SECONDS)
            except asyncio.CancelledError:
                await _close_server(self.process)
                raise
            except Exception as exc:
                traceback.print_exc()
                await _close_server(self.process)
                if isinstance(exc, asyncio.TimeoutError):
                    raise RegistrationBridgeError("当前注册任务的浏览器通信超时") from exc
                if isinstance(exc, (EOFError, ConnectionError)):
                    raise RegistrationBridgeError("当前注册任务的浏览器连接已断开") from exc
                raise RegistrationBridgeError(f"当前注册任务的浏览器通信异常（{type(exc).__name__}）") from exc
            finally:
                if self.cdp is not None:
                    cdp, self.cdp = self.cdp, None
                    if self.process.returncode is None:
                        with suppress(Exception):
                            await page.mouse.up()
                        with suppress(Exception):
                            await cdp.detach()


async def solve_slider(page):
    bridge = _SLIDER_BRIDGES.get(page.context)
    if bridge is None:
        raise RegistrationBridgeError("当前注册页面没有连接浏览器通信通道")
    return await bridge.solve(page)


async def _close_server(process):
    if process is None or process.returncode is not None:
        return
    if process.stdin:
        process.stdin.close()
    try:
        # Drain unread replies while closing so a full pipe cannot block exit.
        await asyncio.wait_for(process.communicate(), timeout=5)
    except asyncio.TimeoutError:
        if process.returncode is None:
            with suppress(ProcessLookupError):
                process.kill()
        await process.communicate()


@asynccontextmanager
async def browser_session(proxy=None, cache=False):
    from playwright.async_api import async_playwright
    try:
        config = json.loads(os.environ["ZCODE2API_REGISTRATION_BROWSER_CONFIG"])
        config["proxy"] = proxy
        node = os.environ["PLAYWRIGHT_NODEJS_PATH"]
    except (KeyError, TypeError, ValueError) as exc:
        traceback.print_exc()
        raise RegistrationBrowserError("注册浏览器运行时配置无效，请检查设置并查看日志") from exc
    process = None
    try:
        async with async_playwright() as playwright:
            try:
                script = Path(__file__).resolve().with_name("browser_server.cjs")
                try:
                    process = await asyncio.create_subprocess_exec(
                        node, str(script),
                        stdin=asyncio.subprocess.PIPE, stdout=asyncio.subprocess.PIPE,
                        limit=8 << 20,
                        creationflags=subprocess.CREATE_NO_WINDOW if os.name == "nt" else 0)
                except (FileNotFoundError, PermissionError) as exc:
                    traceback.print_exc()
                    raise RegistrationBrowserError("注册用 Node.js 无法启动，请检查运行时路径及权限") from exc
                process.stdin.write((json.dumps(config) + "\n").encode("utf-8"))
                await process.stdin.drain()
                ready = json.loads(await asyncio.wait_for(process.stdout.readline(), timeout=70))
                if not ready.get("ok"):
                    print("注册浏览器启动失败:", ready.get("error") or ready.get("code"), file=sys.stderr)
                    if ready.get("code") in ("captcha_playwright_missing", "captcha_browser_missing", "MODULE_NOT_FOUND"):
                        raise RegistrationBrowserError("注册浏览器依赖不可用，请检查设置并查看日志")
                    raise RegistrationBridgeError("当前注册任务的浏览器启动失败，请查看日志")
                browser = await playwright.chromium.connect(ready["endpoint"], timeout=30000)
                context = await browser.new_context(
                    viewport={"width": 1280, "height": 900}, locale="zh-CN", user_agent=USER_AGENT)
            except (RegistrationBrowserError, RegistrationBridgeError):
                raise
            except Exception as exc:
                traceback.print_exc()
                raise RegistrationBridgeError("当前注册任务的浏览器启动或连接失败，请查看日志") from exc
            if cache:
                from . import asset_cache
                await asset_cache.install(context)
            await context.add_init_script(
                "Object.defineProperty(navigator,'webdriver',{get:()=>undefined});")
            _SLIDER_BRIDGES[context] = _SliderBridge(process)
            try:
                yield context
            finally:
                _SLIDER_BRIDGES.pop(context, None)
                try:
                    await context.close()
                finally:
                    await browser.close()
    finally:
        await _close_server(process)
