//go:build windows

package api

// secureSocket 在 Windows 上是空操作。
//
// Windows 的访问控制走 ACL 而非 Unix 权限位，os.Chmod 在这里只能改只读属性，
// 对 socket 没有意义。实际保护来自路径本身：socket 建在
// %LOCALAPPDATA%\cnetwork 下，该目录默认只有当前用户和管理员可写。
func secureSocket(path string) error { return nil }
