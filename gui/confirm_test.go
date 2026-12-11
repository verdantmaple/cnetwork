package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"testing"
)

// Windows 的 MessageBox 只会返回这几个字符串之一。
//
// 取自 Wails v3 beta.2 的 pkg/application/dialogs_windows.go：
//
//	responses := []string{"", "Ok", "Cancel", "Abort", "Retry", "Ignore",
//	                      "Yes", "No", "", "", "Try Again", "Continue"}
//
// 它拿这个结果去和每个按钮的 Label 做字符串比对，相等才调用回调。
var windowsMessageBoxResponses = map[string]bool{
	"Ok": true, "Cancel": true, "Abort": true, "Retry": true,
	"Ignore": true, "Yes": true, "No": true,
	"Try Again": true, "Continue": true,
}

// TestWindowsConfirmLabelsAreMatchable 保证 Windows 版的按钮标签
// 落在 MessageBox 能返回的字符串集合里。
//
// 为什么要专门测这个：Windows 上按钮 Label 不是显示文字，而是**回调的匹配键**
// （系统 MessageBox 只显示自己的预定义按钮）。填了中文就永远匹配不上，
// 点确认后什么都不会发生，且**不报任何错误** —— 这种失败模式极难察觉，
// 上线后表现为「点了确定但软件没退出」。
//
// 测试直接读源文件而不是引用常量，是为了能在 Linux 开发机上跑到。
// 加 //go:build windows 的话本机 go test 会跳过，等于没有防线。
func TestWindowsConfirmLabelsAreMatchable(t *testing.T) {
	consts := parseStringConsts(t, "confirm_windows.go")

	for _, name := range []string{"confirmButtonLabel", "cancelButtonLabel"} {
		val, ok := consts[name]
		if !ok {
			t.Fatalf("confirm_windows.go 里找不到常量 %s", name)
		}
		if !windowsMessageBoxResponses[val] {
			t.Errorf("%s = %q，不是 MessageBox 会返回的值。\n"+
				"Windows 上该标签是回调的匹配键而非显示文字，"+
				"填这个值会导致点击后回调不触发且无任何报错。\n"+
				"可用值：Ok / Cancel / Yes / No / Abort / Retry / Ignore / Try Again / Continue",
				name, val)
		}
	}

	// 问答对话框在 Windows 上固定映射为 MB_YESNO，
	// 用 Ok/Cancel 这类标签同样匹配不上实际返回的 Yes/No。
	if consts["confirmButtonLabel"] != "Yes" {
		t.Errorf("confirmButtonLabel = %q，应当是 \"Yes\" —— "+
			"QuestionDialogType 在 Windows 上映射为 MB_YESNO",
			consts["confirmButtonLabel"])
	}
	if consts["cancelButtonLabel"] != "No" {
		t.Errorf("cancelButtonLabel = %q，应当是 \"No\"", consts["cancelButtonLabel"])
	}
}

// TestNonWindowsConfirmLabelsExist 确认非 Windows 版定义了同名常量。
//
// 少一个的话该平台直接编译失败，本测试是为了更早给出可读的提示。
func TestNonWindowsConfirmLabelsExist(t *testing.T) {
	consts := parseStringConsts(t, "confirm_other.go")
	for _, name := range []string{"confirmButtonLabel", "cancelButtonLabel"} {
		if consts[name] == "" {
			t.Errorf("confirm_other.go 缺少常量 %s", name)
		}
	}
}

// parseStringConsts 解析一个 Go 源文件，返回其中所有字符串常量的名值对。
//
// 直接读源码是刻意的：这两个文件被构建标签分到不同平台，
// 在本机无法同时引用它们的常量。
func parseStringConsts(t *testing.T, path string) map[string]string {
	t.Helper()

	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("解析 %s 失败: %v", path, err)
	}

	out := map[string]string{}
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				if i >= len(vs.Values) {
					continue
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				val, err := strconv.Unquote(lit.Value)
				if err != nil {
					continue
				}
				out[name.Name] = val
			}
		}
	}
	return out
}
