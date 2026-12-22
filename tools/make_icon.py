#!/usr/bin/env python3
"""生成 RaccoonBuddy 图标与启动页 Logo（与 RaccoonBuddy2.ipa 的 App 图标一致）：
亮蓝 #2563EB 底 + 白色小浣熊头（双耳 + 三个蓝色圆孔）。
源图：tools/logo_1024.png（从 RaccoonBuddy2.ipa 的 Assets.car 提取的 1024x1024 图标）。
输出到 app/Assets.xcassets/AppIcon.appiconset/（由 actool_bin 编译为 Assets.car）。
"""
import os
from PIL import Image

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(HERE)
SRC = os.path.join(HERE, "logo_1024.png")
ASSETS = os.path.join(ROOT, "app", "Assets.xcassets")
OUT = os.path.join(ASSETS, "AppIcon.appiconset")
S = 1024

img = Image.open(SRC).convert("RGB")
if img.size != (S, S):
    img = img.resize((S, S), Image.LANCZOS)
os.makedirs(OUT, exist_ok=True)
img.save(os.path.join(OUT, "AppIcon-1024.png"), optimize=True)
print("wrote AppIcon-1024.png to", OUT)
