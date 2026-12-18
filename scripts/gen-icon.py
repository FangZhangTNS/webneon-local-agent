"""Generate crisp multi-resolution brand icons for WebNeon (wla)."""
from __future__ import annotations

import math
import os
import struct
from pathlib import Path
from PIL import Image, ImageDraw

ROOT = Path(__file__).resolve().parent.parent


def render_icon(size: int) -> Image.Image:
    # 4x supersampling for razor-sharp edges at every size
    scale = 4
    s = size * scale
    img = Image.new("RGBA", (s, s), (0, 0, 0, 0))

    # Diagonal brand gradient (#3b6cff -> #6366f1 -> #8b5cf6) with subtle top-left specular glow
    grad = Image.new("RGBA", (s, s), (0, 0, 0, 0))
    px = grad.load()
    for y in range(s):
        ny = y / (s - 1)
        for x in range(s):
            nx = x / (s - 1)
            t = 0.55 * nx + 0.45 * ny
            if t < 0.5:
                k = t * 2.0
                r = int(59 + (99 - 59) * k)
                g = int(108 + (102 - 108) * k)
                b = int(255 + (241 - 255) * k)
            else:
                k = (t - 0.5) * 2.0
                r = int(99 + (139 - 99) * k)
                g = int(102 + (92 - 102) * k)
                b = int(241 + (246 - 241) * k)
            # Soft radial highlight near top-left
            dx = nx - 0.22
            dy = ny - 0.18
            glow = max(0.0, 1.0 - math.hypot(dx, dy) * 1.45)
            r = min(255, int(r + 36 * glow * glow))
            g = min(255, int(g + 42 * glow * glow))
            b = min(255, int(b + 20 * glow * glow))
            px[x, y] = (r, g, b, 255)

    # Rounded squircle mask with small outer margin
    margin = int(s * 0.055)
    radius = int(s * 0.23)
    mask = Image.new("L", (s, s), 0)
    mdraw = ImageDraw.Draw(mask)
    mdraw.rounded_rectangle([margin, margin, s - margin - 1, s - margin - 1], radius=radius, fill=255)
    img.paste(grad, (0, 0), mask)

    # Alpha-composited subtle inner glass highlight border
    rim_layer = Image.new("RGBA", (s, s), (0, 0, 0, 0))
    rim_draw = ImageDraw.Draw(rim_layer)
    rim_w = max(2, int(s * 0.014))
    rim_draw.rounded_rectangle(
        [margin + rim_w, margin + rim_w, s - margin - rim_w - 1, s - margin - rim_w - 1],
        radius=max(1, radius - rim_w),
        outline=(255, 255, 255, 68),
        width=rim_w,
    )
    img = Image.alpha_composite(img, rim_layer)

    fg = Image.new("RGBA", (s, s), (0, 0, 0, 0))
    draw = ImageDraw.Draw(fg)

    # Terminal prompt ">" chevron (left-bottom) symbolizing local shell bridge
    stroke = max(4, int(s * 0.082))
    p1 = (int(s * 0.21), int(s * 0.36))
    p2 = (int(s * 0.42), int(s * 0.55))
    p3 = (int(s * 0.21), int(s * 0.74))
    draw.line([p1, p2, p3], fill=(255, 255, 255, 250), width=stroke, joint="curve")
    cap_r = stroke // 2
    for pt in (p1, p2, p3):
        draw.ellipse([pt[0] - cap_r, pt[1] - cap_r, pt[0] + cap_r, pt[1] + cap_r], fill=(255, 255, 255, 250))

    # Crisp terminal cursor bar "_" (bottom-right)
    bar_h = max(4, int(s * 0.072))
    bar_y0 = int(s * 0.705)
    draw.rounded_rectangle(
        [int(s * 0.48), bar_y0, int(s * 0.77), bar_y0 + bar_h],
        radius=bar_h // 2,
        fill=(198, 234, 255, 245),
    )

    def draw_sparkle(cx: float, cy: float, r: float, fill: tuple[int, int, int, int], pull: float = 0.14) -> None:
        # Sharp concave 4-point Gemini sparkle using 4 quadratic Bezier arcs
        tips = [(cx, cy - r), (cx + r, cy), (cx, cy + r), (cx - r, cy)]
        ctrls = [
            (cx + r * pull, cy - r * pull),
            (cx + r * pull, cy + r * pull),
            (cx - r * pull, cy + r * pull),
            (cx - r * pull, cy - r * pull),
        ]
        pts: list[tuple[float, float]] = []
        seg_steps = 20
        for idx in range(4):
            a = tips[idx]
            c = ctrls[idx]
            b = tips[(idx + 1) % 4]
            for k in range(seg_steps):
                t = k / seg_steps
                mt = 1.0 - t
                x = mt * mt * a[0] + 2 * mt * t * c[0] + t * t * b[0]
                y = mt * mt * a[1] + 2 * mt * t * c[1] + t * t * b[1]
                pts.append((x, y))
        draw.polygon(pts, fill=fill)

    # Primary sharp Gemini-style 4-point star (top-right)
    draw_sparkle(s * 0.67, s * 0.34, s * 0.22, (255, 255, 255, 255), pull=0.14)
    # Secondary small accent sparkle
    draw_sparkle(s * 0.81, s * 0.54, s * 0.085, (214, 242, 255, 240), pull=0.16)

    img = Image.alpha_composite(img, fg)
    return img.resize((size, size), Image.Resampling.LANCZOS)


def write_ico(path: Path, sizes: list[int]) -> None:
    png_blobs: list[tuple[int, bytes]] = []
    from io import BytesIO
    for sz in sizes:
        buf = BytesIO()
        render_icon(sz).save(buf, format="PNG", optimize=True)
        png_blobs.append((sz, buf.getvalue()))

    # ICONDIR header (6 bytes) + ICONDIRENTRY (16 bytes * N)
    count = len(png_blobs)
    header = struct.pack("<HHH", 0, 1, count)
    offset = 6 + 16 * count
    entries = bytearray()
    payload = bytearray()
    for sz, blob in png_blobs:
        w = 0 if sz >= 256 else sz
        h = 0 if sz >= 256 else sz
        entries += struct.pack("<BBBBHHII", w, h, 0, 0, 1, 32, len(blob), offset)
        payload += blob
        offset += len(blob)

    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(header + bytes(entries) + bytes(payload))


def main() -> None:
    assets_dir = ROOT / "assets"
    ext_icons_dir = ROOT / "extension" / "icons"
    win32_dir = ROOT / "internal" / "win32"

    assets_dir.mkdir(parents=True, exist_ok=True)
    ext_icons_dir.mkdir(parents=True, exist_ok=True)

    # 1. Multi-size Windows .ico (16..256px PNG-in-ICO)
    write_ico(assets_dir / "wla.ico", [16, 24, 32, 48, 64, 128, 256])

    # 2. Preview & extension PNGs
    render_icon(256).save(assets_dir / "wla-256.png", format="PNG", optimize=True)
    for sz in (16, 32, 48, 128):
        render_icon(sz).save(ext_icons_dir / f"icon{sz}.png", format="PNG", optimize=True)

    # 3. Embedded runtime PNGs for internal/win32 taskbar/titlebar/tray HICON
    for sz in (16, 32):
        render_icon(sz).save(win32_dir / f"icon{sz}.png", format="PNG", optimize=True)

    print("Generated assets/wla.ico, assets/wla-256.png, extension/icons/icon*.png, internal/win32/icon*.png")


if __name__ == "__main__":
    main()
