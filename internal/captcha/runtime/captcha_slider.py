"""Reusable optional ddddocr worker with centre-to-centre distance mapping."""

import base64
import contextlib
import io
import json
import sys

_detector = None


def detect(request):
    global _detector
    # ddddocr and its dependencies may print during import; stdout is a JSON channel.
    with contextlib.redirect_stdout(sys.stderr):
        import ddddocr
        from PIL import Image

        background = base64.b64decode(request["background"], validate=True)
        piece = base64.b64decode(request["piece"], validate=True)
        if _detector is None:
            _detector = ddddocr.DdddOcr(show_ad=False, det=False, ocr=False)
        target = (_detector.slide_match(piece, background, simple_target=True) or {}).get("target")
        if not target:
            return None
        hole_centre = (float(target[0]) + float(target[2])) / 2 if len(target) == 4 else float(target[0])
        with Image.open(io.BytesIO(piece)) as image:
            box = image.convert("RGBA").getchannel("A").getbbox()
        if not box:
            return None
        scale = request["scale"]
        return round(hole_centre * scale["bg"] - (scale["pzOffset"] + (box[0] + box[2]) / 2 * scale["pz"]))


if __name__ == "__main__":
    # Registration installs its clients in a private directory. Isolated Python
    # ignores PYTHONPATH, so accept only the directory supplied by the launcher.
    if len(sys.argv) > 1:
        sys.path.insert(0, sys.argv[1])
    while True:
        line = sys.stdin.buffer.readline((6 << 20) + 1)
        if not line or len(line) > (6 << 20):
            break
        try:
            value = detect(json.loads(line))
            result = {"distance": value, "available": True}
        except Exception as exc:
            result = {"distance": None, "available": False,
                      "error": "dependency_missing" if isinstance(exc, ModuleNotFoundError) else "worker_error"}
        print(json.dumps(result), flush=True)
