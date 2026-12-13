//go:build !windows

package main

// pathogen_other.go —— 非 Windows 平台的 PATHOGEN 降级实现
//
// Linux / macOS 没有 Win32 托盘和分层窗口，这里提供空实现：
// 逻辑层照常跑（配置、拦截、定时），但视觉动作变成"不支持"。
// 好处是同一套 HTTP 接口在所有平台都能编译、能调试，只是不出来画面。

import "fmt"

type noopPathogen struct{}

func init() { pathogenPlatform = &noopPathogen{} }

func (n *noopPathogen) Caps() PathogenCaps {
	return PathogenCaps{TrayIcons: false, DesktopOverlay: false, GlobalHotkey: false}
}

func (n *noopPathogen) Supports(name string) bool {
	return name != "p_tray" && name != "p_desktop"
}

func (n *noopPathogen) SpawnTrayIcons(count int) (int, error) {
	return 0, fmt.Errorf("当前平台不支持系统托盘刷图标")
}

func (n *noopPathogen) ClearTrayIcons() error { return nil }

func (n *noopPathogen) ShowDesktopOverlay() error {
	return fmt.Errorf("当前平台不支持桌面覆盖层")
}

func (n *noopPathogen) HideDesktopOverlay() error { return nil }
