"""Use the Node Playwright/browser runtime configured on the Settings page."""
import asyncio
from contextlib import asynccontextmanager
import json
import os
from pathlib import Path
import subprocess

USER_AGENT = ("Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 "
              "(KHTML, like Gecko) Chrome/150.0.0.0 Safari/537.36")


class RegistrationBrowserError(RuntimeError):
    """A shared runtime failure must stop the batch instead of creating mailboxes."""


async def _close_server(process):
    if process is None or process.returncode is not None:
        return
    if process.stdin:
        process.stdin.close()
    try:
        await asyncio.wait_for(process.wait(), timeout=5)
    except asyncio.TimeoutError:
        if process.returncode is None:
            process.kill()
        await process.wait()


@asynccontextmanager
async def browser_session(proxy=None, cache=False):
    from playwright.async_api import async_playwright
    process = None
    try:
        async with async_playwright() as playwright:
            try:
                config = json.loads(os.environ["ZCODE2API_REGISTRATION_BROWSER_CONFIG"])
                config["proxy"] = proxy
                script = Path(__file__).resolve().with_name("browser_server.cjs")
                process = await asyncio.create_subprocess_exec(
                    os.environ["PLAYWRIGHT_NODEJS_PATH"], str(script),
                    stdin=asyncio.subprocess.PIPE, stdout=asyncio.subprocess.PIPE,
                    creationflags=subprocess.CREATE_NO_WINDOW if os.name == "nt" else 0)
                process.stdin.write((json.dumps(config) + "\n").encode("utf-8"))
                await process.stdin.drain()
                ready = json.loads(await asyncio.wait_for(process.stdout.readline(), timeout=70))
                if not ready.get("ok"):
                    raise RuntimeError(ready.get("error") or "设置中的注册浏览器启动失败")
                browser = await playwright.chromium.connect(ready["endpoint"], timeout=30000)
                context = await browser.new_context(
                    viewport={"width": 1280, "height": 900}, locale="zh-CN", user_agent=USER_AGENT)
            except Exception as exc:
                raise RegistrationBrowserError("设置页的浏览器运行时无法用于注册：" + str(exc)) from exc
            if cache:
                from . import asset_cache
                await asset_cache.install(context)
            await context.add_init_script(
                "Object.defineProperty(navigator,'webdriver',{get:()=>undefined});")
            try:
                yield context
            finally:
                try:
                    await context.close()
                finally:
                    await browser.close()
    finally:
        await _close_server(process)
