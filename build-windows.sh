#!/usr/bin/env bash
# 在 Linux 上交叉编译出 Windows 可执行文件。
#
# 为什么可行：本项目在 Windows 侧不依赖 CGO —— 网卡枚举走 iphlpapi，
# 出口绑定走 IP_UNICAST_IF，GUI 通过 syscall 调 WebView2，全是
# golang.org/x/sys/windows 的纯 Go 封装。所以不需要 MinGW 之类的
# 交叉工具链，标准 Go 工具链直接就能编。
#
# 好处是不用在 Windows 上维护 Go 环境，也绕开了 .bat 在中文代码页下
# 的编码坑。产物拷过去即可运行。
#
# 用法：
#   ./build-windows.sh              # 编到 bin/
#   ./build-windows.sh /path/to/out # 编到指定目录（比如共享文件夹）

set -euo pipefail

cd "$(dirname "$0")"
OUT="${1:-bin}"
mkdir -p "$OUT"
# 转成绝对路径：下面编 GUI 时要先 cd 进 gui/，相对路径会跟着错位。
OUT="$(cd "$OUT" && pwd)"

export GOOS=windows
export GOARCH=amd64
# 明确关掉 CGO：宿主机装了 gcc 时 Go 可能默认开启，
# 而没有 Windows 交叉工具链的话会直接编译失败。
export CGO_ENABLED=0

echo "[1/3] 编译 daemon..."
go build -o "$OUT/cnetworkd.exe" ./cmd/cnetworkd

echo "[2/3] 编译 GUI（无控制台窗口）..."
# GUI 是独立 module，必须进到 gui/ 下编。
# -H windowsgui 不能省，否则每次打开界面都附带一个控制台窗口。
(cd gui && go build -ldflags "-H windowsgui" -o "$OUT/cnetwork-gui.exe" .)

echo "[3/3] 校验图标资源..."
# 只确认 .rsrc 节存在 —— 图标是通过 PE 资源节嵌入的，
# 缺了 .syso 时 go build 会静默跳过，不校验的话到 Windows 上才发现。
for f in "$OUT/cnetworkd.exe" "$OUT/cnetwork-gui.exe"; do
    if command -v python3 >/dev/null 2>&1; then
        python3 - "$f" <<'PY'
import struct, sys

path = sys.argv[1]
with open(path, 'rb') as fh:
    data = fh.read()

# PE 头偏移存在 DOS 头的 0x3C 处
pe = struct.unpack_from('<I', data, 0x3C)[0]
nsec = struct.unpack_from('<H', data, pe + 6)[0]
opt_size = struct.unpack_from('<H', data, pe + 20)[0]
sec_off = pe + 24 + opt_size

found = None
for i in range(nsec):
    off = sec_off + i * 40
    name = data[off:off + 8].rstrip(b'\x00').decode('ascii', 'replace')
    if name == '.rsrc':
        found = struct.unpack_from('<I', data, off + 16)[0]  # SizeOfRawData
        break

if found:
    print(f"    OK  {path}  .rsrc {found} 字节")
else:
    print(f"    !!  {path}  没有 .rsrc 节 —— 图标没进去")
    sys.exit(1)
PY
    else
        echo "    (无 python3，跳过校验) $f"
    fi
done

echo
echo "完成："
ls -la "$OUT"/cnetworkd.exe "$OUT"/cnetwork-gui.exe
echo
echo "拷到 Windows 时两个文件要放在同一目录 —— GUI 在自己旁边找 daemon。"
