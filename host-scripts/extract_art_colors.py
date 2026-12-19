#!/usr/bin/env python3
import colorsys, io, json, sys, urllib.request
from PIL import Image

url = sys.argv[1] if len(sys.argv) > 1 else ""
if not url:
    print("[]")
    sys.exit(0)

try:
    if url.startswith("file://"):
        with open(url[7:], "rb") as f:
            data = f.read()
    else:
        req = urllib.request.Request(url, headers={"User-Agent": "Mozilla/5.0"})
        with urllib.request.urlopen(req, timeout=4) as resp:
            data = resp.read()

    img = Image.open(io.BytesIO(data)).convert("RGB").resize((40, 40), Image.BILINEAR)
    pal = img.quantize(colors=8, method=Image.Quantize.MEDIANCUT)
    counts = sorted(pal.getcolors() or [], reverse=True)
    palette = pal.getpalette() or []

    scored = []
    for cnt, idx in counts:
        r, g, b = palette[idx*3 : idx*3+3]
        h, s, v = colorsys.rgb_to_hsv(r/255.0, g/255.0, b/255.0)
        if v < 0.12:
            continue
        # Prefer vibrant colors, boost saturation slightly for LEDs
        score = cnt * (0.4 + 2.2 * s) * (0.5 + 0.5 * v)
        s_boost = min(1.0, s * 1.25) if s > 0.15 else s
        v_boost = max(v, 0.55)
        nr, ng, nb = [int(round(c * 255)) for c in colorsys.hsv_to_rgb(h, s_boost, v_boost)]
        scored.append((score, (nr, ng, nb)))

    scored.sort(reverse=True)
    out = []
    for _, rgb in scored:
        # Ensure colors aren't too similar to already picked ones
        if any(sum((rgb[k]-c[k])**2 for k in range(3)) < 3200 for c in out):
            continue
        out.append(rgb)
        if len(out) == 3:
            break

    if not out and scored:
        out = [scored[0][1]]

    print(json.dumps([f"#{r:02x}{g:02x}{b:02x}" for r, g, b in out]))
except Exception:
    print("[]")
