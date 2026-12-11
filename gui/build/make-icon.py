#!/usr/bin/env python3
# 生成 cnetwork 的应用图标。
#
# 图形语义：左侧一个入口点（本地代理端口），向右分叉出三条路径（三张网卡），
# 只有一条被点亮 —— 就是这个工具做的事：流量进一个端口，从指定网卡出去。
#
# 配色取自界面深色主题，保持一致：
#   底  #131417 (--bg)
#   亮  #4ec99a (--ok，表示"这条通")
#   暗  #3a3f48 (--border-strong，未选中的路径)
#
# 用 8 倍超采样后缩放，得到干净的抗锯齿边缘 —— PIL 的绘图本身不做抗锯齿，
# 直接在小尺寸上画会有明显锯齿，尤其是斜线和圆角。
#
# 产物：
#   gui/build/appicon.png        1024x1024，Wails 托盘图标与其他平台用
#   gui/build/windows/icon.ico   6 个尺寸，供 .syso 嵌入 exe
#
# 依赖 Pillow。改动图形后重跑本脚本，再跑 make-syso.go 重新生成资源文件。

import os
from PIL import Image, ImageDraw

S = 8            # 超采样倍数
BASE = 256       # 逻辑画布尺寸
N = BASE * S

BG = (0x13, 0x14, 0x17, 255)
LIT = (0x4e, 0xc9, 0x9a, 255)
# 未选中的路径比界面里的 --border-strong 亮不少：#3a3f48 在 #131417 上
# 对比度只有 1.6:1，缩到 16px 会完全消失，图标就剩一个绿哑铃看不出含义。
DIM = (0x5c, 0x64, 0x72, 255)


def rounded_rect_mask(size, radius):
    """生成圆角矩形的灰度蒙版，用于裁掉背景方块的四角。"""
    m = Image.new("L", (size, size), 0)
    d = ImageDraw.Draw(m)
    d.rounded_rectangle([0, 0, size - 1, size - 1], radius=radius, fill=255)
    return m


def draw_icon():
    """画出完整图标，返回 1024x1024 的 RGBA 图像。"""
    img = Image.new("RGBA", (N, N), (0, 0, 0, 0))
    d = ImageDraw.Draw(img)

    # 背景圆角方块。半径取 22%，接近 Windows 11 与 macOS 的观感。
    bg = Image.new("RGBA", (N, N), BG)
    img.paste(bg, (0, 0), rounded_rect_mask(N, int(N * 0.22)))

    def px(v):
        """逻辑坐标 → 超采样坐标。"""
        return int(v * S)

    # 入口点：所有路径的起点，代表本地监听的那个端口。
    # 靠左放，让分叉张得开 —— 角度太小时三条路径在小尺寸下会糊成一坨。
    hub = (px(56), px(128))
    hub_r = px(23)

    # 三条出口路径。上下两条是没走的网卡，画暗；中间一条点亮。
    end_x = px(202)
    paths = [
        ((end_x, px(52)), DIM, px(15)),   # 上：未选中
        ((end_x, px(204)), DIM, px(15)),  # 下：未选中
        ((end_x, px(128)), LIT, px(24)),  # 中：选中，明显更粗
    ]

    # 先画暗色再画亮色，保证交汇处亮色压在上面。
    for end, color, width in paths:
        d.line([hub, end], fill=color, width=width)

    # 三条路径各给一个端点圆 —— 表达"三个出口都在，只是选了其中一个"。
    # 未选中的画小一些，视觉重量让给亮路径。
    for (ex, ey), color, _ in paths:
        er = px(27) if color == LIT else px(17)
        d.ellipse([ex - er, ey - er, ex + er, ey + er], fill=color)

    # 入口点画在最后，压住三条线的汇聚端，避免线头在圆心处露出毛边。
    d.ellipse([hub[0] - hub_r, hub[1] - hub_r,
               hub[0] + hub_r, hub[1] + hub_r], fill=LIT)

    return img.resize((1024, 1024), Image.LANCZOS)


def main():
    here = os.path.dirname(os.path.abspath(__file__))
    icon = draw_icon()

    png_path = os.path.join(here, "appicon.png")
    icon.save(png_path)
    print("写入", png_path)

    # Windows 需要多尺寸 .ico：资源管理器按视图大小挑不同的一张，
    # 缺小尺寸的话它会自己缩 256 那张，结果在任务栏上糊成一团。
    ico_dir = os.path.join(here, "windows")
    os.makedirs(ico_dir, exist_ok=True)
    ico_path = os.path.join(ico_dir, "icon.ico")
    sizes = [(16, 16), (24, 24), (32, 32), (48, 48), (64, 64),
             (128, 128), (256, 256)]
    icon.save(ico_path, format="ICO", sizes=sizes)
    print("写入", ico_path, "尺寸", [s[0] for s in sizes])


if __name__ == "__main__":
    main()
