"""Aliyun slider detection and pointer interaction."""

import asyncio
import math
import random
from urllib.parse import urlsplit
from weakref import WeakSet



from .slider import (CONFIG_JS, GEOM_JS, TEXT_JS, decode_data_url, find_gap)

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


# Measured Aliyun V3 mapping: piece_moved = A*drag^2 + B*drag + C.
DRAG_A, DRAG_B, DRAG_C = 0.00355, 0.0770, -0.005


def inverse_drag(gap):
    """Mouse travel needed for the piece to move `gap` px."""
    disc = DRAG_B * DRAG_B - 4 * DRAG_A * (DRAG_C - gap)
    if disc < 0:
        return gap
    return (-DRAG_B + math.sqrt(disc)) / (2 * DRAG_A)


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


_OCR = None


def _ocr():
    """ddddocr slide_match model (lazy, ~2s to load)."""
    global _OCR
    if _OCR is None:
        import ddddocr
        _OCR = ddddocr.DdddOcr(show_ad=False, det=False, ocr=False)
    return _OCR


def ddddocr_distance(bg_bytes, piece_bytes, scale):
    """Hole distance via ddddocr, mapped centre-to-centre like termux-zcode does."""
    from PIL import Image
    import io

    res = _ocr().slide_match(piece_bytes, bg_bytes, simple_target=True)
    target = (res or {}).get("target")
    if not target:
        return 0, 0.0
    if len(target) == 4:
        hole_c = (float(target[0]) + float(target[2])) / 2.0
    else:
        hole_c = float(target[0])

    piece = Image.open(io.BytesIO(piece_bytes))
    box = piece.split()[3].getbbox()
    piece_c = (box[0] + box[2]) / 2.0

    distance = round(hole_c * scale["bg"] - (scale["pzOffset"] + piece_c * scale["pz"]))
    print(f"     ddddocr 命中 x={hole_c:.0f} 块心={piece_c:.1f} → 距离 {distance}px")
    return distance, 999.0


async def image_bytes(page, src):
    """Challenge images arrive either inline or as an https URL; fetch both."""
    if not src:
        return b""
    if src.startswith("data:"):
        return decode_data_url(src)
    resp = await page.request.get(src, timeout=15000)
    return await resp.body()


async def solve(page, attempt, logs, prev_src=""):
    if page not in _VERIFICATION_PAGES:
        page.on("response", _log_verification_response)
        _VERIFICATION_PAGES.add(page)
    logs.clear()
    state = await trigger_captcha(page)
    if not (state.get("bgW") or 0) > 50 or not state.get("bg") or not state.get("piece"):
        print(f"  [{attempt}] 拼图未就绪")
        return "fail", prev_src

    scale = await page.evaluate("""() => {
        const img = document.getElementById('aliyunCaptcha-img');
        const pz = document.getElementById('aliyunCaptcha-puzzle');
        const ir = img.getBoundingClientRect();
        const pr = pz.getBoundingClientRect();
        return {
            bg: ir.width / (img.naturalWidth || ir.width),
            pz: pr.width / (pz.naturalWidth || pr.width),
            pzOffset: pr.left - ir.left
        };
    }""")
    bg_bytes = await image_bytes(page, state["bg"])
    piece_bytes = await image_bytes(page, state["piece"])
    distance = None
    delta = 0.0
    detected = {}
    try:
        distance, delta = ddddocr_distance(bg_bytes, piece_bytes, scale)
        detected["ddddocr"] = distance
    except Exception as exc:
        print(f"  [{attempt}] ddddocr 失败: {str(exc)[:60]}")
    try:
        bright, _ = find_gap(bg_bytes, piece_bytes, scale["bg"])
        if bright:
            detected["bright"] = bright
    except Exception:
        pass
    if distance is None and detected.get("bright"):
        distance = detected["bright"]

    # Rebuild candidates for each challenge; include every pixel offset because
    # the two detectors can disagree and only the server verdict confirms a pass.
    cands = []
    for off in range(0, 9):
        for base in (detected.get("ddddocr"), detected.get("bright")):
            if not base:
                continue
            for v in ((base,) if off == 0 else (base + off, base - off)):
                v = max(5, int(v))
                if v not in cands:
                    cands.append(v)
    if cands:
        distance = cands[min(attempt - 1, len(cands) - 1)]
        if attempt > 1:
            print(f"  [{attempt}] 候选 {distance}px (ddddocr={detected.get('ddddocr')} "
                  f"bright={detected.get('bright')})")
    if not distance or distance < 5:
        print(f"  [{attempt}] 缺口识别失败")
        return "fail", state.get("bg", "")

    geo0 = await page.evaluate(GEOM_JS)
    if not geo0.get("strip") or not geo0.get("handle"):
        print(f"  [{attempt}] 缺少拼图元素")
        return "fail", state.get("bg", "")
    target_left = geo0["img"]["left"] + distance

    h = geo0["handle"]
    sx, sy = h["left"] + h["w"] / 2, h["top"] + h["h"] / 2

    # Unfocused windows can drop mouse press/release events; emulate focus via CDP.
    try:
        cdp = await page.context.new_cdp_session(page)
        await cdp.send("Emulation.setFocusEmulationEnabled", {"enabled": True})
    except Exception as exc:
        print(f"    焦点模拟失败: {str(exc)[:60]}")
    try:
        await page.bring_to_front()
    except Exception:
        pass
    await page.wait_for_timeout(400)

    geo0 = await page.evaluate(GEOM_JS)
    h = geo0["handle"]
    sx, sy = h["left"] + h["w"] / 2, h["top"] + h["h"] / 2
    print(f"    几何: img={geo0['img']} strip={geo0['strip']} handle={h} "
          f"focus={await page.evaluate('() => document.hasFocus()')}")

    start_left = geo0["strip"]["left"]

    # The SDK samples pointer movement before the drag as well as during it.
    for _ in range(random.randint(2, 3)):
        await page.mouse.move(sx + random.uniform(-70, 70), sy + random.uniform(-45, 45))
        await asyncio.sleep(random.uniform(0.05, 0.13))
    await page.mouse.move(sx, sy)
    await asyncio.sleep(random.uniform(0.12, 0.30))

    engaged = False
    for press_try in range(1, 4):
        await page.mouse.move(sx, sy)
        await asyncio.sleep(0.15)
        await page.mouse.down()
        await asyncio.sleep(0.1)
        await page.mouse.move(sx + 12, sy)
        await asyncio.sleep(0.08)
        geo = await page.evaluate(GEOM_JS)
        if abs(geo["strip"]["left"] - start_left) > 0.2:
            engaged = True
            break
        await page.mouse.up()
        print(f"  [{attempt}] 按下未生效（第 {press_try} 次），重试")
        await asyncio.sleep(0.4)

    if not engaged:
        print(f"  [{attempt}] 滑块未能拖动（焦点问题）")
        return "fail", state.get("bg", "")

    cx = sx + 6
    cy = sy
    # Invert the calibrated mapping and scale drag duration with distance.
    drag_total = inverse_drag(distance)
    print(f"    反解: 需要拼图移动 {distance}px → 鼠标拖 {drag_total:.1f}px")
    total_ms = max(260.0, min(1000.0, 190.0 + drag_total * 2.6)) * random.uniform(0.9, 1.15)
    steps = max(22, min(58, int(drag_total / 5.2)))
    per_ms = total_ms / steps
    print(f"    节奏: {steps} 帧 / {total_ms:.0f}ms")
    for i in range(1, steps + 1):
        t = i / steps
        eased = 1 - (1 - t) ** 3
        x = sx + 6 + (drag_total - 6) * eased
        y = sy + math.sin(t * math.pi) * random.uniform(-0.7, 0.7)
        await page.mouse.move(x, y)
        await asyncio.sleep(per_ms / 1000.0 * random.uniform(0.75, 1.25))
    cx = sx + drag_total

    if random.random() < 0.5:
        over = random.uniform(2.0, 5.0)
        await page.mouse.move(cx + over, cy)
        await asyncio.sleep(random.uniform(0.035, 0.075))
        for i in range(1, 7):
            await page.mouse.move(cx + over * (1 - i / 6), cy)
            await asyncio.sleep(random.uniform(0.012, 0.026))
    await asyncio.sleep(random.uniform(0.10, 0.20))

    for _ in range(3):
        geo = await page.evaluate(GEOM_JS)
        moved = geo["strip"]["left"] - start_left
        remaining = distance - moved
        if abs(remaining) <= 1.0:
            break
        drag_now = cx - sx
        slope = max(0.35, 2 * DRAG_A * drag_now + DRAG_B)
        cx += max(-30.0, min(30.0, remaining / slope))
        await page.mouse.move(cx, cy)
        await asyncio.sleep(random.uniform(0.07, 0.13))
    await asyncio.sleep(random.uniform(0.08, 0.15))

    geo = await page.evaluate(GEOM_JS)
    print(f"  [{attempt}] 缺口 {distance}px | 拼图 {geo['strip']['left']:.1f} "
          f"目标 {target_left:.1f} 误差 {geo['strip']['left'] - target_left:+.1f}px")
    await asyncio.sleep(0.15)
    await page.mouse.up()

    for _ in range(15):
        await page.wait_for_timeout(400)
        joined = " ".join(logs)
        text = await page.evaluate(TEXT_JS) or ""
        # 不能用 "通过" in text：页面上任何地方出现“通过”都会误判，
        # 结果就是带着无效 token 去 POST signup，白白拉高风控分。
        if "滑动成功" in joined or "验证通过" in text:
            print(f"  [{attempt}] 服务端回执: 通过")
            return "pass", state.get("bg", "")
        if "验证失败" in joined or "失败" in text:
            print(f"  [{attempt}] 服务端回执: 失败")
            return "fail", state.get("bg", "")
    return "fail", state.get("bg", "")
