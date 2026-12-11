//go:build windows

package main

// 确认对话框的按钮标签 —— Windows 上这两个值不能改成中文。
//
// Wails v3 beta.2 在 Windows 上用系统的 MessageBox 实现问答对话框，
// 它只有预定义按钮（QuestionDialogType 映射为 MB_YESNO），
// **自定义标签根本不会显示**。而回调是这样匹配的
// （pkg/application/dialogs_windows.go）：
//
//	responses := []string{"", "Ok", "Cancel", ..., "Yes", "No", ...}
//	result := responses[button]
//	for _, b := range m.dialog.Buttons {
//	    if b.Label == result {   // ← 按英文字符串比对
//	        b.Callback()
//	    }
//	}
//
// 也就是说 Label 在这里的作用不是显示文字，而是**回调的匹配键**。
// 填中文的话永远匹配不上，点了确认什么都不会发生 —— 这正是
// 「点了确定但软件没退出」那个 bug 的成因。
//
// 用户实际看到的是系统本地化后的按钮（中文 Windows 上是「是」「否」），
// 所以填英文不影响界面观感。
const (
	confirmButtonLabel = "Yes"
	cancelButtonLabel  = "No"
)
