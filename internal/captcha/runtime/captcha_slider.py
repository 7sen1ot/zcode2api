"""Optional ddddocr detector, using the working version's centre-to-centre mapping."""

import base64
import contextlib
import io
import json
import sys


def detect(request):
    # ddddocr and its dependencies may print during import; stdout is a JSON channel.
    with contextlib.redirect_stdout(sys.stderr):
        import ddddocr
        from PIL import Image

        background = base64.b64decode(request["background"], validate=True)
        piece = base64.b64decode(request["piece"], validate=True)
        detector = ddddocr.DdddOcr(show_ad=False, det=False, ocr=False)
        target = (detector.slide_match(piece, background, simple_target=True) or {}).get("target")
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
    try:
        value = detect(json.loads(sys.stdin.buffer.read(4 << 20)))
        print(json.dumps({"distance": value, "available": True}))
    except Exception:
        print('{"distance":null,"available":false}')
