# cnetwork-gui

cnetwork 的桌面界面，基于 [Wails v3](https://v3.wails.io/)（用 Go 编写桌面应用的框架）。

界面不含业务逻辑，只是 `cnetworkd` 控制接口的前端：启动时自动拉起同目录下的 `cnetworkd`，
退出界面不会停止代理。构建方法和使用说明见仓库根目录的 [README.md](../README.md#图形界面)。

```bash
cd frontend && npm install && npm run build   # 先打包前端，产物在 frontend/dist/
cd .. && go build -o ../bin/cnetwork-gui .    # 再编译（Windows 加 -ldflags "-H windowsgui"）
```
