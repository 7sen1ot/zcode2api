"""Solve the Aliyun slider: base64 images -> template match -> human-like drag."""

import base64
import io

import numpy as np
from PIL import Image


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

GEOM_JS = """
() => {
  const g = id => {
    const e = document.getElementById(id);
    if (!e) return null;
    const r = e.getBoundingClientRect();
    return {left: r.left, top: r.top, w: r.width, h: r.height};
  };
  return {img: g('aliyunCaptcha-img'), strip: g('aliyunCaptcha-puzzle'),
          handle: g('aliyunCaptcha-sliding-slider'), track: g('aliyunCaptcha-sliding-body')};
}
"""


def decode_data_url(url):
    _, _, payload = url.partition(",")
    return base64.b64decode(payload)


def _dilate(mask, steps):
    out = mask.copy()
    for _ in range(steps):
        cur = out.copy()
        out[1:, :] |= cur[:-1, :]
        out[:-1, :] |= cur[1:, :]
        out[:, 1:] |= cur[:, :-1]
        out[:, :-1] |= cur[:, 1:]
    return out


def find_gap(bg_bytes, piece_bytes, scale=1.0):
    """The slot is a *brightened* (white-ish) silhouette of the piece, not a darkened one."""
    bg = Image.open(io.BytesIO(bg_bytes)).convert("L")
    piece = Image.open(io.BytesIO(piece_bytes))
    bg_gray = np.asarray(bg, dtype=np.float32)
    alpha = np.asarray(piece.split()[3])
    full = alpha > 100
    if not full.any():
        print("    滑块图为空")
        return None

    rows = np.where(full.any(axis=1))[0]
    cols = np.where(full.any(axis=0))[0]
    top, bottom = int(rows.min()), int(rows.max()) + 1
    left, right = int(cols.min()), int(cols.max()) + 1
    mask = full[top:bottom, left:right]
    ph, pw = mask.shape
    ring = _dilate(mask, 6) & ~_dilate(mask, 2)
    print(f"    滑块 {pw}x{ph} @y={top} 左缘={left} 掩码={int(mask.sum())} 缩放={scale:.4f}")

    scored = []
    for x in range(0, bg_gray.shape[1] - pw + 1):
        window = bg_gray[top:top + ph, x:x + pw]
        if window.shape != mask.shape:
            continue
        inside = float(window[mask].mean())
        outside = float(window[ring].mean()) if ring.sum() else 0.0
        scored.append((inside - outside, x))
    if not scored:
        return None

    scored.sort(reverse=True)
    print("    变亮前三:", [(round(d, 1), x) for d, x in scored[:3]])
    best_delta, best_x = scored[0]
    distance = round((best_x - left) * scale)
    print(f"    缺口 x={best_x} → 拖动 {distance}px (亮化量 {best_delta:.1f})")
    return distance, best_delta
