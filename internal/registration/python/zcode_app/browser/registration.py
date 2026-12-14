"""Run the browser steps with the mailbox and network supplied by the workflow."""

import asyncio
import base64
import json
import os
import re
import secrets
import string
import time
import urllib.parse
import uuid

import requests

from ..storage import ip_ledger
from . import captcha
from .session import USER_AGENT, browser_session
from .captcha import REAL_TOKEN_JS, solve
from .tokens import fetch_zcode_cli_token, parse_jwt_sub

_T0 = time.time()


def _el():
    return f"{time.time() - _T0:.0f}s"


async def _poll(fn, timeout_ms, step=150):
    """Poll until fn returns a truthy value or timeout_ms expires."""
    end = time.time() + timeout_ms / 1000.0
    last = None
    while True:
        try:
            last = await fn()
        except Exception:
            last = None
        if last:
            return last
        if time.time() >= end:
            return last
        await asyncio.sleep(step / 1000.0)

# zcode CLI 的 OAuth 客户端 id（zcode.z.ai/login 点入口后就是这个）
OAUTH_CLIENT_ID = "client_P8X5CMWmlaRO9gyO-KSqtg"

CONFIG_JS = captcha.CONFIG_JS

OPEN_ZAI_JS = """() => {
  const els = Array.from(document.querySelectorAll('button, a, [role=button]'));
  const t = els.find(e => {
    const s = (e.innerText || '').trim();
    return s.includes('Z.ai') && /登录|Sign in|Log in|账号/.test(s) && s.length < 40;
  });
  if (t) { t.click(); return t.innerText.trim(); }
  return '';
}"""

# 同一入口在中英文界面下文案不同，按候选列表逐个尝试
CLICK_ANY_JS = """(labels) => {
  const els = Array.from(document.querySelectorAll('button, a, div, span, p'));
  const txt = e => (e.innerText || '').trim();
  for (const label of labels) {
    const exact = els.find(e => txt(e) === label);
    if (exact) { exact.click(); return txt(exact); }
  }
  for (const label of labels) {
    const loose = els.find(e => txt(e).toLowerCase().includes(label.toLowerCase())
                                 && txt(e).length < 30);
    if (loose) { loose.click(); return txt(loose); }
  }
  return '';
}"""

SIGNUP_LABELS = ["注册", "Sign up", "Sign Up", "Register", "Create account", "注册账号"]

BLOCK_HOSTS = ("google-analytics", "googletagmanager", "doubleclick", "sentry",
               "hotjar", "clarity.ms", "mixpanel", "segment.io", "posthog",
               "facebook", "umami", "cnzz", "cloudflareinsights", "googlesyndication")
KEEP_IMAGE_HOSTS = ("z.ai", "aliyun", "alicdn", "aliyuncs")


async def install_throttle(page):
    """Opt-in filtering: blocking resources can advance load before the UI is ready."""
    if os.environ.get("ZAI_BLOCK_RESOURCES", "0") != "1":
        return

    async def handler(route):
        req = route.request
        url, rtype = req.url, req.resource_type
        try:
            if rtype in ("font", "media") or any(h in url for h in BLOCK_HOSTS):
                return await route.abort()
            if rtype == "image" and not any(h in url for h in KEEP_IMAGE_HOSTS):
                return await route.abort()
        except Exception:
            pass
        return await route.continue_()

    await page.route("**/*", handler)
LOGIN_LABELS = ["登录", "Sign in", "Sign In", "Log in", "Login", "登录 / 注册"]


def _has_run(pw, n=3):
    """是否含 n 位升序/降序连续串（如 abc、234、987）。"""
    for i in range(len(pw) - n + 1):
        vals = [ord(c) for c in pw[i:i + n]]
        if all(vals[k] + 1 == vals[k + 1] for k in range(n - 1)):
            return True
        if all(vals[k] - 1 == vals[k + 1] for k in range(n - 1)):
            return True
    return False


def make_password():
    """密码须含字母和数字，避免连续序列及相邻重复导致表单静默拒绝。"""
    letters = "abcdefghjkmnpqrstuvwxyz"
    digits = "23456789"
    while True:
        body = "".join(secrets.choice(letters) for _ in range(6))
        body += "".join(secrets.choice(digits) for _ in range(4))
        pwd = f"Zk{body}x9"
        if re.search(r"(.)\\1", pwd):   # 任何相邻重复
            continue
        if _has_run(pwd):
            continue
        return pwd


def make_name():
    return "".join(secrets.choice(string.ascii_lowercase) for _ in range(5))


def read_verify_link(mail_service, inbox, timeout=180, name=""):
    link, messages = mail_service.wait_verify_link(inbox, timeout=timeout)
    if messages:
        raw = json.dumps(messages[0], ensure_ascii=False)
        i = raw.find("verify_email")
        if i >= 0:
            print("  邮件原文:", raw[max(0, i - 80):i + 320].replace("\\n", " "))
        else:
            print("  邮件里没有 verify_email，字段:", list(messages[0].keys()))
            print("  片段:", raw[:300])
    if link and "username=" not in link and name:
        # 详情接口超时/被截断时（慢代理上很常见），链接会缺 username，
        # z.ai 就会回“参数无效”。username 就是注册时填的名称，直接补上。
        from urllib.parse import quote
        link = f"{link}&username={quote(name)}"
        print("  补 username:", name)
    if not link:
        print("  超时未收到验证邮件，当前邮件数:", len(messages))
    return link


def activate(link, proxies=None):
    query = urllib.parse.parse_qs(urllib.parse.urlparse(link).query)
    payload = {"token": query.get("token", [""])[0],
               "username": query.get("username", [""])[0],
               "email": query.get("email", [""])[0]}
    resp = requests.post("https://chat.z.ai/api/v1/auths/verify_email", json=payload,
                         headers={"User-Agent": USER_AGENT, "Origin": "https://chat.z.ai",
                                  "Referer": "https://chat.z.ai/auth"}, timeout=30,
                         proxies=proxies)
    return resp.status_code, resp.text[:160]


async def solve_until_pass(page, logs, tries=None):
    tries = tries or int(os.environ.get("ZAI_CAPTCHA_TRIES", "3"))
    prev = ""
    for attempt in range(1, tries + 1):
        status, prev = await solve(page, attempt, logs, prev)
        if status == "pass":
            return True
        if status == "lowconf":
            await page.wait_for_timeout(500)
            continue
        await page.wait_for_timeout(1200)
    return False


async def warm_captcha(page, tries=3):
    """Require an SDK challenge before filling forms; resource timeouts can leave it inert."""
    for i in range(1, tries + 1):
        try:
            await page.locator("#aliyunCaptcha-captcha-body").first.click(timeout=4000)
        except Exception:
            pass
        for _ in range(12):
            await page.wait_for_timeout(600)
            st = await page.evaluate(CONFIG_JS)
            if (st.get("bgW") or 0) > 50:
                try:
                    await page.locator("#aliyunCaptcha-btn-close").first.click(timeout=2500)
                except Exception:
                    pass
                await page.wait_for_timeout(600)
                print(f"    验证码就绪 (第 {i} 次)")
                return True
        print(f"    验证码未起来，重载重试 ({i}/{tries})")
        await page.reload(wait_until="domcontentloaded", timeout=45000)
        await page.wait_for_timeout(2500)
    return False


def oauth_entry_url():
    """Include OAuth parameters to bypass the regional redirect from the bare auth URL."""
    state = base64.urlsafe_b64encode(json.dumps({
        "nonce": str(uuid.uuid4()),
        "app_return_to": "https://zcode.z.ai/",
        "redirect_uri": "https://zcode.z.ai/login",
    }).encode()).decode().rstrip("=")
    return ("https://chat.z.ai/auth?response_type=code"
            f"&client_id={OAUTH_CLIENT_ID}"
            "&redirect_uri=https%3A%2F%2Fzcode.z.ai%2Flogin"
            f"&state={state}")


async def goto_auth(page):
    # OAuth 可直接进入授权页；注册表单仍需在页面内切换。
    if os.environ.get("ZAI_DIRECT_AUTH", "1") != "0":   # 默认直达，置 0 回退
        t0 = time.time()
        await page.goto(oauth_entry_url(), wait_until="load", timeout=120000)
        try:
            await page.wait_for_load_state("networkidle", timeout=15000)
        except Exception:
            pass
        print(f"直达授权页: {page.url[:60]} ({time.time()-t0:.1f}s)")
        return

    # 必须等 load（含图片/字体），否则会在页面还残缺时就开始点击
    await page.goto("https://zcode.z.ai/login", wait_until="load", timeout=120000)
    try:
        await page.wait_for_load_state("networkidle", timeout=20000)
    except Exception:
        pass
    await page.wait_for_timeout(2000)
    # 点击入口后要等路由跳转；慢网络下第一下常常点空，所以重试几轮
    for attempt in range(1, 5):
        if "chat.z.ai/auth" in page.url:
            break
        picked = ""
        try:
            loc = page.locator("text=使用 Z.ai 账号登录").first
            await loc.wait_for(state="visible", timeout=30000)
            await loc.click(timeout=20000)      # 真实鼠标事件；JS click 有时不触发路由
            picked = "使用 Z.ai 账号登录"
        except Exception:
            # 页面跳转可能销毁执行上下文，允许短暂重试。
            picked = ""
            for _ in range(3):
                try:
                    picked = await page.evaluate(OPEN_ZAI_JS)   # 英文界面/结构变化时兜底
                    break
                except Exception as exc:
                    if "Execution context" not in str(exc) and "navigation" not in str(exc):
                        break
                    await page.wait_for_timeout(1500)
            if not picked:
                try:
                    await page.locator("text=/使用 .{0,3}Z\\.ai 账号登录/").first.click(timeout=8000)
                    picked = "(模糊匹配)"
                except Exception:
                    pass
        print(f"入口[{attempt}]:", picked or "(未找到)")
        try:
            await page.wait_for_url(lambda u: "chat.z.ai/auth" in u, timeout=20000)
            break
        except Exception:
            await page.wait_for_timeout(1500)
    print("当前地址:", page.url[:70])
    await page.wait_for_timeout(2500)


async def register(inbox, mail_service, network):
    """Drive the external UI; return an exit code and account data, never write credentials."""
    address = inbox["address"]
    password = make_password()
    full_name = make_name()
    print(f"[{_el()}] 新邮箱: {address}，名称: {full_name}")
    proxy = network.browser_proxy
    egress_ip = network.egress_ip

    async with browser_session(proxy=proxy, cache=True) as context:
        page = context.pages[0] if context.pages else await context.new_page()

        logs = []
        signup_bodies = []
        for pg in context.pages:
            await install_throttle(pg)
        page.on("console", lambda m: logs.append(m.text))

        async def on_response(resp):
            if "/api/v1/auths/signup" in resp.url:
                try:
                    signup_bodies.append((resp.status, await resp.text()))
                except Exception:
                    pass

        def on_request(req):
            # the posted body is the ground truth for what password was sent
            if "/auths/signup" in req.url or "/auths/signin" in req.url:
                try:
                    print("   请求体:", (req.post_data or "")[:170])
                except Exception:
                    pass

        netlog = []

        async def on_all(resp):
            req = resp.request
            if req.method not in ("POST", "PUT"):
                return
            if "/api/" not in resp.url:
                return
            try:
                body = (await resp.text())[:160]
            except Exception:
                body = ""
            retry_after = resp.headers.get("retry-after") or ""
            netlog.append((resp.status, resp.url.split("?")[0][-52:],
                           (req.post_data or "")[:120], body, retry_after))
            if "finish_signup" in resp.url and resp.status >= 400:
                try:
                    rejection = await resp.json()
                except Exception:
                    rejection = {}
                if not isinstance(rejection, dict):
                    rejection = {}
                print("完成注册接口拒绝:", {"status": resp.status,
                      "code": rejection.get("code"), "message": rejection.get("message"),
                      "retry_after_seconds": rejection.get("retry_after_seconds"),
                      "retry_after_header": retry_after})

        page.on("response", lambda r: asyncio.create_task(on_response(r)))
        page.on("response", lambda r: asyncio.create_task(on_all(r)))
        page.on("request", on_request)

        await goto_auth(page)

        picked = await page.evaluate(CLICK_ANY_JS, SIGNUP_LABELS)
        print("注册入口:", picked or "(未找到)")
        if not picked:
            await page.wait_for_timeout(2500)
            picked = await page.evaluate(CLICK_ANY_JS, SIGNUP_LABELS)
            print("注册入口(重试):", picked or "(仍未找到)")
        await _poll(lambda: page.locator("input[type=text]").count(), 2000) or None
        if not await warm_captcha(page):
            # 某些出口可加载注册页却不挂载滑块，停止本轮以免空等。
            print("验证码控件不可用，放弃本轮（建议换 VPN 节点）")
            ip_ledger.record(egress_ip, "captcha_fail", email=address,
                             note="captcha widget never mounted")
            return 4, None
        await _poll(lambda: page.locator("input[type=text]").count(), 2000) or None
        # 预热可能重载页面；以名字输入框判断是否仍处于注册表单。
        for attempt in range(4):
            if await page.locator("input[type=text]").count():
                break
            again = await page.evaluate(CLICK_ANY_JS, SIGNUP_LABELS)
            print(f"表单不在，重点注册入口({attempt+1}):", again or "(未找到)")
            await page.wait_for_timeout(2500)
        fields = await page.evaluate("""() => Array.from(document.querySelectorAll('input'))
            .map(e => `${e.type}|${e.placeholder||''}`)""")
        print("注册表单:", fields)
        if not any(f.startswith("text|") for f in fields):
            print("   URL:", page.url[:70])
            print("   页面:", (await page.inner_text("body"))[:150].replace("\n", " | "))
            return 1, None

        name_input = page.locator("input[type=text]").first
        await name_input.wait_for(state="visible", timeout=60000)
        await name_input.fill(full_name)
        await page.wait_for_timeout(300)
        await page.locator("input[type=email]").first.fill(address)
        await page.wait_for_timeout(300)
        await page.locator("input[type=password]").first.fill(password)
        await page.wait_for_timeout(500)

        if not await solve_until_pass(page, logs):
            print("注册滑块未通过")
            ip_ledger.record(egress_ip, "captcha_fail", email=address)
            return 4, None
        print(f"[{_el()}] 注册滑块通过")
        ip_ledger.record(egress_ip, "ok", email=address)

        clicked = await page.evaluate(
            CLICK_ANY_JS, ["创建账号", "Create account", "Sign up", "Register"])
        print("点击创建账号:", clicked)
        await _poll(lambda: bool(signup_bodies), 6000) or None
        if signup_bodies:
            status, body = signup_bodies[-1]
            print(f"[{_el()}] signup 响应: {status} {body[:150]}")
        print("页面:", (await page.inner_text("body"))[:220].replace("\n", " | "))

        # 账号需在邮件链接的「完成注册」表单中激活；跳过仅作兜底。
        token = ""
        link = read_verify_link(mail_service, inbox, name=full_name)
        print(f"[{_el()}] 验证链接:", link if link else "(未收到)")
        if not link:
            skipped = await page.evaluate(
                CLICK_ANY_JS, ["跳过", "Skip", "跳过验证", "稍后验证", "Continue"])
            if skipped:
                print("没收到邮件，尝试跳过验证:", skipped)
                await page.wait_for_timeout(6000)
                token = await page.evaluate(REAL_TOKEN_JS)
                print("   跳过后 token=" + ("有" if token else "无") +
                      " | URL:", page.url[:60])

        # Verification may establish the browser session without a separate sign-in.
        if link:
            try:
                await page.goto(link, wait_until="domcontentloaded", timeout=45000)
                token = await _poll(lambda: page.evaluate(REAL_TOKEN_JS), 3500) or ""
                # 注册申请已成功时，验证页加载失败仍可重试。
                for _try in range(0 if token else 3):
                    try:
                        _txt = await page.evaluate(
                            "() => (document.body.innerText || '').slice(0, 200)")
                    except Exception:
                        _txt = ""
                    if "页面加载失败" not in _txt and "网络不稳定" not in _txt:
                        break
                    print(f"   验证页加载失败，重载 {_try + 1}/3")
                    try:
                        await page.reload(wait_until="domcontentloaded", timeout=45000)
                    except Exception:
                        pass
                    await page.wait_for_timeout(2500)
                if not token:
                    token = await page.evaluate(REAL_TOKEN_JS)
                print("浏览器验证: token=" + ("有" if token else "无") +
                      " | URL:", page.url[:70])
                if not token:
                    dump = await page.evaluate("""() => ({
                        text: document.body.innerText.replace(/\\s+/g, ' ').slice(0, 160),
                        ls: Object.keys(localStorage),
                        ss: Object.keys(sessionStorage),
                        cookie: document.cookie.length,
                        buttons: Array.from(document.querySelectorAll('button'))
                            .map(b => (b.innerText || '').trim()).filter(Boolean).slice(0, 8)
                    })""")
                    print("   验证页:", dump)

                    # The account password is set here, not on the initial signup form.
                    pwd_boxes = page.locator("input[type=password]")
                    # Form text can appear before the inputs finish mounting.
                    for _ in range(6):
                        if await pwd_boxes.count():
                            break
                        await page.wait_for_timeout(1200)
                    n_pwd = await pwd_boxes.count()
                    print("   密码框数量:", n_pwd)
                    if n_pwd:
                        for i in range(n_pwd):
                            await pwd_boxes.nth(i).click()
                            await pwd_boxes.nth(i).fill("")
                            await pwd_boxes.nth(i).type(password, delay=35)
                            await page.wait_for_timeout(180)
                        name_box = page.locator("input[type=text]").first
                        if await name_box.count():
                            if not (await name_box.input_value()):
                                await name_box.fill(full_name)
                        form_state = await page.evaluate("""() => {
                            const ins = Array.from(document.querySelectorAll('input'))
                                .map(i => `${i.type}|${i.placeholder || ''}|len=${i.value.length}`);
                            const b = Array.from(document.querySelectorAll('button'))
                                .find(x => (x.innerText || '').includes('完成注册'));
                            return {ins, disabled: b ? b.disabled : null,
                                    btnText: b ? b.innerText.trim() : null};
                        }""")
                        print("   表单:", form_state)
                        for attempt in range(1, 4):
                            try:
                                submit = page.locator(
                                    "button:has-text('完成注册'), button:has-text('Complete'), "
                                    "button:has-text('Create account'), button:has-text('Sign up')").first
                                await submit.click(timeout=5000)
                            except Exception as exc:
                                print("   点击异常:", str(exc)[:70])
                            await _poll(lambda: page.evaluate(REAL_TOKEN_JS), 4500) or ""
                            token = await page.evaluate(REAL_TOKEN_JS)
                            if token:
                                break
                            hint = await page.evaluate("""() => {
                                const el = document.querySelector('[role=alert], .toast, .error, [aria-invalid="true"]');
                                return (el && el.innerText ? el.innerText : '').trim();
                            }""")
                            recent = [n for n in netlog if 'finish_signup' in n[1]]
                            status = recent[-1][0] if recent else None
                            print(f"   第{attempt}次提交未成，提示: {(hint or '(空)')[:90]}"
                                  f" finish_signup={status}")
                            if status == 429:
                                # 邮箱级 429 可等待；响应体的网络级长限流需放弃出口。
                                body_txt = recent[-1][3] if recent else ""
                                m = re.search(r'"retry_after_seconds"\s*:\s*(\d+)', body_txt)
                                if m and int(m.group(1)) > 1800:
                                    hrs = int(m.group(1)) / 3600
                                    print(f"   该出口被限流 {hrs:.1f} 小时（网络级），放弃本轮")
                                    ip_ledger.record(egress_ip, "net_blocked", email=address,
                                                     note=f"SIGNUP_RATE_LIMITED {hrs:.1f}h",
                                                     hold_seconds=int(m.group(1)))
                                    return 5, None
                                ra = 0
                                try:
                                    ra = int(float((recent[-1][4] if recent else 0) or 0))
                                except (TypeError, ValueError):
                                    ra = 0
                                wait = ra if ra > 0 else int(os.environ.get("ZAI_429_WAIT", "65"))
                                wait += 3
                                print(f"   被限流(429)，按 Retry-After 等待 {wait}s")
                                await page.wait_for_timeout(wait * 1000)
                                token = await page.evaluate(REAL_TOKEN_JS)
                            if attempt == 2:
                                # 点击被吞掉时用原生 form.submit 兜底
                                fired = await page.evaluate("""() => {
                                    const b = Array.from(document.querySelectorAll('button'))
                                        .find(x => (x.innerText || '').includes('完成注册'));
                                    const f = b && b.form;
                                    if (!f) return 'no-form';
                                    if (f.requestSubmit) { f.requestSubmit(b); return 'requestSubmit'; }
                                    f.submit(); return 'submit';
                                }""")
                                print("   原生表单提交:", fired)
                                await _poll(lambda: page.evaluate(REAL_TOKEN_JS), 4500) or ""
                                token = await page.evaluate(REAL_TOKEN_JS)
                                if token:
                                    break
                            if attempt == 3:
                                break
                            # 换一个必然合规的密码重填（页面规则：无连续/重复字符）
                            password = make_password()
                            for k in range(n_pwd):
                                box = pwd_boxes.nth(k)
                                await box.click()
                                await box.fill("")
                                await box.type(password, delay=30)
                                await page.wait_for_timeout(150)
                            print("   改用新密码重试:", password)
                        if not token:
                            try:
                                await page.locator('input[type=password]').last.press('Enter')
                            except Exception:
                                pass
                            await _poll(lambda: page.evaluate(REAL_TOKEN_JS), 4000) or ""
                            token = await page.evaluate(REAL_TOKEN_JS)
                            print('   回车兜底后 token=' + ('有' if token else '无'))
                        print("   设置密码后: token=" + ("有" if token else "无") +
                              " | URL:", page.url[:70])
                        if token:
                            ck = await context.cookies()
                            print("   cookies:", [(c["name"], c["domain"], len(c["value"]))
                                                  for c in ck if c["value"]])
                            print("   localStorage:", await page.evaluate(
                                "() => Object.keys(localStorage).map(k => k + '=' + String(localStorage.getItem(k)).length)"))
                        if not token:
                            print("   网络:", netlog[-5:] if netlog else "无 POST")
                            print("   页面:", (await page.inner_text("body"))[:160].replace("\n", " | "))
            except Exception as exc:
                print("浏览器验证异常:", str(exc)[:70])
            if not token:
                print("HTTP 激活:", *activate(link, proxies=network.requests_proxies))

        # 未完成注册便没有有效密码，不能用重新登录补救。
        if not token:
            print("未拿到会话（完成注册未成功），本轮放弃，不进入登录页")
            return 1, None

        print("登录成功 | sub:", parse_jwt_sub(token), "| URL:", page.url)

        # Grab the CLI (Coding Plan) token FIRST, while the chat.z.ai session is
        # still fresh. The CLI authorize URL lives on chat.z.ai; once we detour to
        # zcode.z.ai that session is gone and the page renders a login form
        # instead of the consent screen.
        zcode = await fetch_zcode_cli_token(page, requests_proxy=(network.requests_proxies or {}).get("https"))
        print("OAuth(1):", "已取得" if zcode else "未取得")

        # Finish the OAuth consent: the app lands on chat.z.ai/auth/oauth/authorize
        # and only redirects to zcode.z.ai with ?code= after approval.
        if not zcode and "/oauth/authorize" in page.url:
            # NB: check the host, not a substring — the authorize URL carries
            # redirect_uri=https%3A%2F%2Fzcode.z.ai%2Flogin, so `"zcode.z.ai" in url`
            # is true from the start and would skip the consent click entirely.
            for step in range(5):
                if page.url.startswith("https://zcode.z.ai"):
                    break
                info = await page.evaluate("""() => {
                    const ticked = [];
                    document.querySelectorAll('input[type=checkbox]').forEach(b => {
                        if (!b.checked) { b.click(); ticked.push('input'); }
                    });
                    document.querySelectorAll('[role=checkbox]').forEach(el => {
                        if (el.getAttribute('aria-checked') !== 'true') { el.click(); ticked.push('aria'); }
                    });
                    const btns = Array.from(document.querySelectorAll('button, a[role=button], [role=button]'))
                        .map(b => (b.innerText || '').trim()).filter(t => t && t.length < 20);
                    const rx = /^(继续|允许|同意|授权|确认|Agree|Allow|Continue|Authorize)$/i;
                    const el = Array.from(document.querySelectorAll('button, a[role=button], [role=button]'))
                        .find(b => rx.test((b.innerText || '').trim()) && !b.disabled);
                    if (el) el.click();
                    return {ticked, clicked: el ? (el.innerText || '').trim() : null,
                            btns: btns.slice(0, 10),
                            text: document.body.innerText.replace(/\\s+/g, ' ').slice(0, 140)};
                }""")
                print(f"   授权第{step + 1}步: 勾选={info.get('ticked')} 点击={info.get('clicked')} "
                      f"| 按钮={info.get('btns')}")
                await page.wait_for_timeout(2200)
            print("   授权后 URL:", page.url[:80])

        if not zcode:
            if not page.url.startswith("https://zcode.z.ai"):
                await page.goto("https://zcode.z.ai/", wait_until="domcontentloaded", timeout=40000)
            await page.wait_for_timeout(2500)
            zcode = await fetch_zcode_cli_token(page, requests_proxy=(network.requests_proxies or {}).get("https"))
            print("OAuth(2):", "已取得" if zcode else "未取得")

        if not zcode or not zcode.get("cli_jwt"):
            print("CLI OAuth 授权未取得凭证，本轮失败，不导出网页登录 token")
            return 1, None

        result = {"email": address, "password": password, "name": full_name,
                  "web_jwt": token, "sub": parse_jwt_sub(token),
                  "zcode": zcode or {}, "saved_at": time.strftime("%Y-%m-%d %H:%M:%S")}
        return 0, result
