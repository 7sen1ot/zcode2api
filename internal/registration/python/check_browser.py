"""Check the configured browser bridge before a batch creates any mailboxes."""
import asyncio
import sys

sys.dont_write_bytecode = True
sys.path.insert(0, sys.argv[1])

from zcode_app.browser.session import browser_session


async def main():
    async with browser_session() as context:
        page = await context.new_page()
        await page.set_content("<title>registration-runtime-ready</title>")
        if await page.title() != "registration-runtime-ready":
            raise RuntimeError("注册浏览器连接校验失败")
    print("注册浏览器启动、Python 连接及资源回收检查通过")


if __name__ == "__main__":
    asyncio.run(main())
