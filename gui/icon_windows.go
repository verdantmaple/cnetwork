//go:build windows

package main

// 给窗口补上标题栏左上角的小图标。
//
// 为什么需要这段代码：Windows 的窗口有两个图标槽，
//
//	ICON_BIG    任务栏、Alt+Tab 切换器
//	ICON_SMALL  标题栏左上角
//
// 而 Wails v3 beta.2 在 webview_window_windows.go 里只发了 ICON_BIG：
//
//	func (w *windowsWebviewWindow) setIcon(icon w32.HICON) {
//	    w32.SendMessage(w.hwnd, w32.WM_SETICON, w32.ICON_BIG, icon)
//	}
//
// ICON_SMALL 没设置时，系统回退到窗口类的 hIconSm，而 Wails 注册窗口类时
// 用的是 IDI_APPLICATION（系统默认图标）。结果就是任务栏图标对了、
// 标题栏还是白板。这里直接补发一条 ICON_SMALL 消息。
//
// 图标从 exe 自己的资源里取，资源 ID 与 Wails 约定的一致（见 tools/mksyso）。

import (
	"fmt"
	"log"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"golang.org/x/sys/windows"
)

var (
	moduser32 = windows.NewLazySystemDLL("user32.dll")

	procLoadImageW       = moduser32.NewProc("LoadImageW")
	procSendMessageW     = moduser32.NewProc("SendMessageW")
	procGetSystemMetrics = moduser32.NewProc("GetSystemMetrics")
)

const (
	wmSetIcon = 0x0080
	iconSmall = 0

	imageIcon      = 1
	lrDefaultColor = 0x0000
	lrShared       = 0x8000

	smCXSmIcon = 49
	smCYSmIcon = 50

	// GET_MODULE_HANDLE_EX_FLAG_UNCHANGED_REFCOUNT
	getModuleHandleUnchangedRefcount = 0x00000002

	// 与 tools/mksyso 生成的 RT_GROUP_ICON 资源 ID 一致。
	// 这个值同时被 Wails 硬编码用于加载 ICON_BIG，改动必须两边同步。
	appIconResourceID = 3
)

// applyTitleBarIcon 异步等待窗口就绪后，给它设置标题栏小图标。
//
// 为什么要等：窗口是在 app.Run() 里才真正创建的，此前 NativeWindow()
// 返回 nil。Wails v3 beta.2 没有暴露"窗口已创建"的可靠钩子
// （WindowShow 在首次显示时不一定触发），所以这里用轮询 ——
// 笨但确定，且只在启动时跑一次。
//
// 失败不影响任何功能，只是标题栏继续显示系统默认图标，因此只记日志。
func applyTitleBarIcon(window *application.WebviewWindow) {
	go func() {
		// 5 秒足够覆盖冷启动；超时就放弃，不要一直占着一个 goroutine。
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			h := window.NativeWindow()
			if h != nil {
				if err := setSmallIcon(uintptr(h)); err != nil {
					log.Printf("设置标题栏图标失败: %v", err)
				}
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		log.Printf("等待窗口句柄超时，标题栏图标未设置")
	}()
}

// setSmallIcon 从本 exe 的资源里加载小尺寸图标并挂到窗口上。
//
// hwnd 是目标窗口句柄。返回错误时窗口保持原样（系统默认图标）。
func setSmallIcon(hwnd uintptr) error {
	// 按系统的小图标尺寸加载 —— 高 DPI 下不是固定的 16x16。
	// 尺寸给对了，Windows 会从 .ico 里挑最接近的那张，避免缩放糊掉。
	cx := getSystemMetrics(smCXSmIcon)
	cy := getSystemMetrics(smCYSmIcon)
	if cx == 0 || cy == 0 {
		cx, cy = 16, 16
	}

	// 取本 exe 的模块句柄，图标资源就在它里面。
	// UNCHANGED_REFCOUNT：不增加模块引用计数，因此不需要配套的 FreeLibrary。
	// 对 exe 自身模块本来也无所谓（进程活着它就在），但不留悬着的引用更干净。
	var inst windows.Handle
	if err := windows.GetModuleHandleEx(getModuleHandleUnchangedRefcount, nil, &inst); err != nil {
		return fmt.Errorf("取模块句柄: %w", err)
	}

	// LR_SHARED 让系统缓存并复用这个图标句柄，
	// 也意味着不需要（且不应该）调用 DestroyIcon 释放它。
	hIcon, _, callErr := procLoadImageW.Call(
		uintptr(inst),
		uintptr(appIconResourceID), // 数字资源 ID 直接当指针传，等价于 MAKEINTRESOURCE
		imageIcon,
		uintptr(cx),
		uintptr(cy),
		lrDefaultColor|lrShared,
	)
	if hIcon == 0 {
		return fmt.Errorf("从资源 ID %d 加载图标失败: %v", appIconResourceID, callErr)
	}

	procSendMessageW.Call(hwnd, wmSetIcon, iconSmall, hIcon)
	return nil
}

// getSystemMetrics 包一层 GetSystemMetrics，失败返回 0 由调用方兜底。
func getSystemMetrics(index int32) int32 {
	r, _, _ := procGetSystemMetrics.Call(uintptr(index))
	return int32(r)
}
