//go:build windows

package main

// daemonHint 是控制面连不上时给用户的提示。
//
// Windows 上 cnetworkd 不是系统服务，需要手动运行或配置为开机自启，
// 因此提示的是可执行文件的用法而不是服务管理命令。
const daemonHint = "无法连接 cnetworkd。请先在命令行运行 cnetworkd.exe run（GUI 只是它的前端，通道由 daemon 持有）"
