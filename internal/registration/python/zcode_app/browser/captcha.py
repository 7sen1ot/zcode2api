"""Registration page trigger and SDK result adapter for the shared slider."""

from urllib.parse import urlsplit
from weakref import WeakSet

from .session import solve_slider

CONFIG_JS = """
() => {
  const bgImg = document.getElementById('aliyunCaptcha-img');
  const pieceImg = document.getElementById('aliyunCaptcha-puzzle');
  const floatWin = document.getElementById('aliyunCaptcha-window-float');
  const handle = document.getElementById('aliyunCaptcha-sliding-slider');
  const rect = el => { if (!el) return null; const r = el.getBoundingClientRect();
    return {left: r.left, top: r.top, w: r.width, h: r.height}; };
  const bgRect = rect(bgImg);
  return {
    bg: bgImg ? bgImg.src : '',
    piece: pieceImg ? pieceImg.src : '',
    box: !!document.getElementById('aliyunCaptcha-img-box'),
    handle: !!handle,
    bgW: bgRect ? bgRect.w : 0,
    handleW: handle ? handle.getBoundingClientRect().width : 0,
    floatOpen: floatWin ? getComputedStyle(floatWin).display !== 'none' : false
  };
}
"""

TEXT_JS = """
() => {
  const el = document.getElementById('aliyunCaptcha-captcha-text')
          || document.getElementById('aliyunCaptcha-sliding-text');
  return el ? el.innerText : '';
}
"""

_VERIFICATION_PAGES = WeakSet()
_VERIFICATION_REASONS = {
    "T001": "服务端校验通过",
    "F001": "风险策略不通过",
    "F008": "验证数据重复提交",
    "F010": "同 IP 访问频率超出限制",
    "F011": "同设备访问频率超出限制",
    "F015": "验证交互不通过（可能包括拼图位置不正确）",
}


async def _log_verification_response(response):
    """Log the actual SDK verdict; HTTP 200/Success alone does not mean a pass."""
    host = urlsplit(response.url).hostname or ""
    if not (host.endswith(".captcha-open.aliyuncs.com") and "-verify." in host):
        return
    try:
        body = await response.json()
    except Exception:
        return
    result = body.get("Result") if isinstance(body, dict) else None
    if not isinstance(result, dict) or type(result.get("VerifyResult")) is not bool:
        return
    code = result.get("VerifyCode")
    if not (isinstance(code, str) and len(code) == 4 and code[0] in "TF" and code[1:].isdigit()):
        code = "未知"
    verdict = "通过" if result["VerifyResult"] else "拒绝"
    reason = _VERIFICATION_REASONS.get(code, "未收录的服务端验证结果码")
    print(f"    验证码真实回执: {verdict} VerifyCode={code}：{reason}")


REAL_TOKEN_JS = """
() => {
  const raw = localStorage.getItem('token') || localStorage.getItem('access_token') || '';
  if (!raw) return '';
  try {
    const p = raw.split('.')[1].replace(/-/g, '+').replace(/_/g, '/');
    const payload = JSON.parse(decodeURIComponent(escape(atob(p))));
    const email = String(payload.email || '');
    if (!email || email.startsWith('guest-')) return '';
    return raw;
  } catch (e) { return ''; }
}
"""


async def trigger_captcha(page):
    """Judge visibility by layout; image URLs remain after the popup closes."""
    def open_state(st):
        return (st.get("bgW") or 0) > 50 and (st.get("handleW") or 0) > 5

    state = await page.evaluate(CONFIG_JS)
    print(f"    触发: bgW={state.get('bgW')} handleW={state.get('handleW')} "
          f"floatOpen={state.get('floatOpen')} data={str(state.get('bg',''))[:12]}")
    if open_state(state):
        return state

    # An open panel with unloaded images requires refresh, preserving the form.
    if state.get("floatOpen") and (state.get("bgW") or 0) < 50:
        try:
            btn = page.locator("#aliyunCaptcha-btn-refresh").first
            print(f"    刷新按钮: count={await btn.count()} visible={await btn.is_visible()}")
            if await btn.count() and await btn.is_visible():
                await btn.click(timeout=3000)
                for i in range(12):
                    await page.wait_for_timeout(600)
                    state = await page.evaluate(CONFIG_JS)
                    if open_state(state):
                        print(f"    刷新成功 (第 {i + 1} 次轮询)")
                        return state
                print(f"    刷新后仍无图: bgW={state.get('bgW')} "
                      f"floatOpen={state.get('floatOpen')}")
        except Exception as exc:
            print(f"    刷新异常: {str(exc)[:70]}")

    for i in range(6):
        for sel in ("#aliyunCaptcha-captcha-body", "#captcha-element"):
            try:
                loc = page.locator(sel).first
                if await loc.count() and await loc.is_visible():
                    await loc.click(timeout=4000)
                    break
            except Exception:
                continue
        else:
            try:
                await page.locator("text=点击开始验证").first.click(timeout=3000)
            except Exception:
                pass
        for _ in range(10):
            await page.wait_for_timeout(700)
            state = await page.evaluate(CONFIG_JS)
            if open_state(state):
                return state
    return state


async def solve(page, attempt, logs):
    if page not in _VERIFICATION_PAGES:
        page.on("response", _log_verification_response)
        _VERIFICATION_PAGES.add(page)
    logs.clear()
    state = await trigger_captcha(page)
    if not (state.get("bgW") or 0) > 50 or not state.get("bg") or not state.get("piece"):
        print(f"  [{attempt}] 拼图未就绪")
        return "fail"

    result = await solve_slider(page)
    if not result.get("ok"):
        print(f"  [{attempt}] 共享滑块未完成: {result.get('code', 'captcha_runtime_error')}")
        return "fail"
    print(f"  [{attempt}] 共享滑块拖动距离 {result['distance']}px")

    # The page's SDK still owns the registration ticket and form submission.
    for _ in range(15):
        await page.wait_for_timeout(400)
        joined = " ".join(logs)
        text = await page.evaluate(TEXT_JS) or ""
        if "滑动成功" in joined or "验证通过" in text:
            print(f"  [{attempt}] 服务端回执: 通过")
            return "pass"
        if "验证失败" in joined or "失败" in text:
            print(f"  [{attempt}] 服务端回执: 失败")
            return "fail"
    return "fail"
