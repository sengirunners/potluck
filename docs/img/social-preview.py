#!/usr/bin/env python3
"""Draws Potluck's GitHub social preview image: docs/img/social-preview.svg and social-preview.png (1280x640).

    python3 -I docs/img/social-preview.py

The picture is the squat tiffin mark, Geist (fonts/GeistVF.woff2, embedded in the SVG so the file draws the same
anywhere) and the picnic scene (social-scene.webp, a render of the home page's picnic on the page's paper colour).
The PNG is the SVG screenshotted by headless Chrome (CHROME names the binary).

GitHub shows this image under Settings > Social preview; this script never uploads it.
"""
import base64
import html
import os
import subprocess
import tempfile

HERE = os.path.dirname(os.path.abspath(__file__))
W, H = 1280, 640
PAPER, INK, SOFT = "#FBF6EC", "#1F1A14", "#5D554B"

# The tiffin mark (the squat one; macos/PotluckMenu/icon/AppIcon.svg holds the same drawing), 512 unit grid.
TIFFIN = (
    '<defs><linearGradient id="red" gradientUnits="userSpaceOnUse" x1="110" y1="470" x2="400" y2="130">'
    '<stop offset="0" stop-color="#8a1d13"/><stop offset=".55" stop-color="#d23a26"/><stop offset="1" stop-color="#f26a3f"/></linearGradient></defs>'
    '<g transform="translate(256 256) scale(1.12) translate(-256 -233)">'
    '<path d="M152 178V150C152 72 360 72 360 150V178" fill="none" stroke="#2b1611" stroke-width="20" stroke-linecap="round" stroke-linejoin="round"/>'
    '<path fill="url(#red)" d="M112 193.0C112 141.0 182 132 256 132C330 132 400 145.0 400 197.0Q256 243.0 112 193.0Z"/>'
    '<circle cx="256" cy="124" r="13" fill="#2b1611"/>'
    '<path fill="url(#red)" d="M112 209.0Q256 265.0 400 225.0V271.0Q400 285.0 386 289.2Q256 326.6 126 285.6Q112 281.0 112 267.0Z"/>'
    '<path fill="url(#red)" d="M112 287.0Q256 343.0 400 303.0V358.0Q400 372.0 386 377.1Q256 421.5 126 368.0Q112 362.0 112 348.0Z"/></g>'
)


def b64(name):
    with open(os.path.join(HERE, name), "rb") as f:
        return base64.b64encode(f.read()).decode()


def text(x, y, s, size, color, weight, extra=""):
    return (f'<text x="{x}" y="{y}" font-size="{size}" fill="{color}" font-weight="{weight}" dominant-baseline="middle" '
            f'style="letter-spacing:{extra}">{html.escape(s)}</text>')


def picture():
    style = ("<style>@font-face{font-family:Geist;font-weight:100 900;src:url(data:font/woff2;base64,"
             + b64("fonts/GeistVF.woff2") + ") format('woff2')}text{font-family:Geist,'Helvetica Neue',Arial,sans-serif}</style>")
    body = "".join([
        f'<rect width="{W}" height="{H}" fill="{PAPER}"/>',
        f'<image x="560" y="17" width="720" height="606" href="data:image/webp;base64,{b64("social-scene.webp")}"/>',
        f'<svg x="72" y="60" width="64" height="64" viewBox="0 0 512 512">{TIFFIN}</svg>',
        text(148, 94, "Potluck", 44, INK, 700, "-1px"),
        text(72, 230, "Put your team's", 76, INK, 700, "-3px"),
        text(72, 318, "idle machines", 76, INK, 700, "-3px"),
        '<text x="72" y="406" font-size="76" font-weight="700" dominant-baseline="middle" style="letter-spacing:-3px" fill="url(#redtext)">to work<tspan fill="'
        + INK + '">.</tspan></text>',
        text(72, 506, "Self-hosted GitHub Actions runners and", 28, SOFT, 400),
        text(72, 544, "sandboxes for coding agents. Free, Apache-2.0.", 28, SOFT, 400),
    ])
    grad = ('<linearGradient id="redtext" gradientUnits="userSpaceOnUse" x1="72" y1="440" x2="340" y2="370">'
            '<stop offset="0" stop-color="#9a2216"/><stop offset=".6" stop-color="#d23a26"/><stop offset="1" stop-color="#f26a3f"/></linearGradient>')
    return (f'<svg width="{W}" height="{H}" viewBox="0 0 {W} {H}" xmlns="http://www.w3.org/2000/svg"><defs>{grad}</defs>{style}{body}</svg>')


def chrome():
    named = os.environ.get("CHROME")
    mac = "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
    return named or (mac if os.path.exists(mac) else "google-chrome")


def render(svg_path, png_path):
    with tempfile.TemporaryDirectory() as profile:
        subprocess.run([chrome(), "--headless=new", "--disable-gpu", f"--user-data-dir={profile}", "--hide-scrollbars",
                        f"--window-size={W},{H}", "--virtual-time-budget=5000", f"--screenshot={png_path}",
                        "file://" + os.path.abspath(svg_path)], check=True, timeout=60, stdout=subprocess.DEVNULL,
                       stderr=subprocess.DEVNULL)


if __name__ == "__main__":
    svg_path, png_path = os.path.join(HERE, "social-preview.svg"), os.path.join(HERE, "social-preview.png")
    with open(svg_path, "w") as f:
        f.write(picture() + "\n")
    render(svg_path, png_path)
    print(f"wrote {svg_path} and {png_path} ({os.path.getsize(png_path)} bytes)")
