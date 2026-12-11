//go:build linux

package main

// daemonHint 是控制面连不上时给用户的提示。
// 两个平台的启动方式完全不同，写死一个会误导另一个平台的用户。
const daemonHint = "无法连接 cnetworkd。请确认服务已启动：systemctl --user status cnetworkd"
