//go:build windows

package main

// tray_windows.go —— 纯 Win32 API 实现的系统托盘
//
// 为什么不用第三方库？因为这台机器网络代理不通，拉不到 getlantern/systray。
// 更重要的是：直接调 user32.dll / shell32.dll 才能看清托盘到底是怎么工作的 ——
// 注册窗口类、建隐藏窗口收消息、Shell_NotifyIcon 挂图标、TrackPopupMenu 弹菜单。
// 对想学底层的人来说，这比调一个封装好的库有价值得多。
//
// 全程只用标准库 syscall，零外部依赖，离线可编译。

import (
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"unsafe"
)

// ---------------- Win32 常量 ----------------
const (
	wsOverlapped = 0x00000000
	csHRedraw    = 0x0002
	csVRedraw    = 0x0001

	wmDestroy       = 0x0002
	wmCommand       = 0x0111
	wmUser          = 0x0400
	wmTrayIcon      = wmUser + 1
	wmLButtonUp     = 0x0204
	wmLButtonDblClk = 0x0203
	wmRButtonUp     = 0x0205
	wmHotKey        = 0x0312

	nimAdd     = 0x00000000
	nimDelete  = 0x00000002
	nifMessage = 0x00000001
	nifIcon    = 0x00000002
	nifTip     = 0x00000004

	idiExclamation = 32515 // 系统自带警告图标，省得自己准备 .ico 文件

	modAlt      = 0x0001
	modControl  = 0x0002
	modShift    = 0x0004
	modNoRepeat = 0x4000
	vkP         = 0x50 // 'P'

	mfString       = 0x00000000
	mfPopup        = 0x00000010
	mfSeparator    = 0x00000800
	tpmLeftAlign   = 0x0000
	tpmRightButton = 0x0002

	vkF12 = 0x7B
	vkX   = 0x58 // 'X'

	idOpen  = 1001
	idPanic = 1002
	idBake  = 1003
	idBSOD  = 1004
	idExit  = 1005

	// PATHOGEN 子菜单项，统一从 2001 起编号
	idPathTray      = 2001
	idPathRansom    = 2002
	idPathUpdate    = 2003
	idPathFormat    = 2004
	idPathAV        = 2005
	idPathDesktop   = 2006
	idPathProcs     = 2007
	idPathCountdown = 2008
	idPathKeyWarn   = 2009
	idPathBanner    = 2010
	idPathClear     = 2011
)

// ---------------- DLL 与函数 ----------------
var (
	user32   = syscall.NewLazyDLL("user32.dll")
	shell32  = syscall.NewLazyDLL("shell32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")

	pRegisterClassEx  = user32.NewProc("RegisterClassExW")
	pCreateWindowEx   = user32.NewProc("CreateWindowExW")
	pGetMessage       = user32.NewProc("GetMessageW")
	pTranslateMessage = user32.NewProc("TranslateMessage")
	pDispatchMessage  = user32.NewProc("DispatchMessageW")
	pDefWindowProc    = user32.NewProc("DefWindowProcW")
	pPostQuitMessage  = user32.NewProc("PostQuitMessage")
	pCreatePopupMenu  = user32.NewProc("CreatePopupMenu")
	pAppendMenu       = user32.NewProc("AppendMenuW")
	pTrackPopupMenu   = user32.NewProc("TrackPopupMenu")
	pDestroyMenu      = user32.NewProc("DestroyMenu")
	pSetForeground    = user32.NewProc("SetForegroundWindow")
	pGetCursorPos     = user32.NewProc("GetCursorPos")
	pLoadIcon         = user32.NewProc("LoadIconW")
	pRegisterHotKey   = user32.NewProc("RegisterHotKey")
	pUnregisterHotKey = user32.NewProc("UnregisterHotKey")

	pShellNotifyIcon = shell32.NewProc("Shell_NotifyIconW")
	pGetModuleHandle = kernel32.NewProc("GetModuleHandleW")
)

// ---------------- 结构体 ----------------
// 这些结构体的字段顺序和类型必须与 Win32 ABI 一致。
// Go 会自动插入对齐填充，所以只要字段顺序对，unsafe.Sizeof 就是正确的 cbSize。
type wndClassExW struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     syscall.Handle
	hIcon         syscall.Handle
	hCursor       syscall.Handle
	hbrBackground syscall.Handle
	lpszMenuName  *uint16
	lpszClassName *uint16
	hIconSm       syscall.Handle
}

type point struct {
	X int32
	Y int32
}

type notifyIconDataW struct {
	cbSize           uint32
	hwnd             syscall.Handle
	uID              uint32
	uFlags           uint32
	uCallbackMessage uint32
	hIcon            syscall.Handle
	szTip            [128]uint16
	dwState          uint32
	dwStateMask      uint32
	szInfo           [256]uint16
	uTimeout         uint32
	szInfoTitle      [64]uint16
	dwInfoFlags      uint32
	guidItem         syscall.GUID
	hBalloonIcon     syscall.Handle
}

type msg struct {
	hwnd     syscall.Handle
	message  uint32
	wParam   uintptr
	lParam   uintptr
	time     uint32
	pt       point
	lPrivate uint32
}

// ---------------- 全局状态 ----------------
var (
	trayEngine    *Engine
	trayPort      int
	trayClassName *uint16 // 必须活得比窗口久，所以放全局变量
)

func utf16Ptr(s string) *uint16 {
	p, err := syscall.UTF16PtrFromString(s)
	if err != nil {
		return nil
	}
	return p
}

func utf16Slice(s string) []uint16 {
	u, err := syscall.UTF16FromString(s)
	if err != nil {
		return nil
	}
	return u
}

func controlURL() string {
	return fmt.Sprintf("http://127.0.0.1:%d/", trayPort)
}

// trayWndProc 是窗口过程。签名全用 uintptr 是为了兼容 syscall.NewCallback 的要求。
// 任何参数类型上的偏差都会导致回调ABI错位，进而随机崩溃，这里务必保持一致。
func trayWndProc(hwnd uintptr, message uintptr, wParam uintptr, lParam uintptr) uintptr {
	switch uint32(message) {
	case wmTrayIcon:
		switch lParam {
		case wmRButtonUp:
			showTrayMenu(hwnd)
		case wmLButtonUp, wmLButtonDblClk:
			openBrowser(controlURL())
		}
		return 0

	case wmCommand:
		switch wParam & 0xffff {
		case idOpen:
			openBrowser(controlURL())
		case idPanic:
			trayEngine.Panic()
		case idBake:
			trayEngine.Bake(10, 4)
		case idBSOD:
			trayEngine.BSOD(6, "0x0000007B")
		case idExit:
			pPostQuitMessage.Call(0)

		// PATHOGEN 子菜单 —— 每个只触发对应效果，参数走引擎的安全上限
		case idPathTray:
			trayEngine.PathogenTrigger("p_tray", 30, 0)
		case idPathRansom:
			trayEngine.PathogenTrigger("p_ransom", 20, 0)
		case idPathUpdate:
			trayEngine.PathogenTrigger("p_update", 25, 0)
		case idPathFormat:
			trayEngine.PathogenTrigger("p_format", 20, 0)
		case idPathAV:
			trayEngine.PathogenTrigger("p_av", 25, 0)
		case idPathDesktop:
			trayEngine.PathogenTrigger("p_desktop", 30, 0)
		case idPathProcs:
			trayEngine.PathogenTrigger("p_procs", 20, 0)
		case idPathCountdown:
			trayEngine.PathogenTrigger("p_countdown", 30, 0)
		case idPathKeyWarn:
			trayEngine.PathogenTrigger("p_keywarn", 40, 0)
		case idPathBanner:
			trayEngine.PathogenTrigger("p_banner", 20, 0)
		case idPathClear:
			trayEngine.PathogenClearAll()
		}
		return 0

	case wmPathogenShowOverlay:
		// 覆盖层必须在有消息循环的线程上创建。
		createOverlay()
		return 0

	case wmPathogenHideOverlay:
		destroyOverlay()
		return 0

	case wmHotKey:
		// wParam 低 16 位是热键 ID
		switch wParam & 0xffff {
		case 1:
			// Ctrl+Shift+Alt+P —— 全局紧急制动（连 PATHOGEN 一起清）
			trayEngine.Panic()
		case 2, 4:
			// F12 / Ctrl+Shift+F12 —— PATHOGEN 专用强制清除（防止自己过度）
			trayEngine.PathogenClearAll()
		case 3:
			// Ctrl+Shift+Alt+X —— 一键切换托盘刷屏
			if trayEngine.PathogenActive("p_tray") {
				trayEngine.PathogenStop("p_tray")
			} else {
				trayEngine.PathogenTrigger("p_tray", 30, 0)
			}
		}
		return 0

	case wmDestroy:
		pPostQuitMessage.Call(0)
		return 0
	}

	ret, _, _ := pDefWindowProc.Call(hwnd, message, wParam, lParam)
	return ret
}

// showTrayMenu 在光标位置弹出右键菜单。
func showTrayMenu(hwnd uintptr) {
	var pt point
	pGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))

	menu, _, _ := pCreatePopupMenu.Call()
	if menu == 0 {
		return
	}

	pAppendMenu.Call(menu, mfString, idOpen, uintptr(unsafe.Pointer(utf16Ptr("打开控制台"))))
	pAppendMenu.Call(menu, mfSeparator, 0, 0)
	pAppendMenu.Call(menu, mfString, idBSOD, uintptr(unsafe.Pointer(utf16Ptr("模拟蓝屏 (6s)"))))
	pAppendMenu.Call(menu, mfString, idBake, uintptr(unsafe.Pointer(utf16Ptr("快速烤机 (10s)"))))
	pAppendMenu.Call(menu, mfSeparator, 0, 0)

	// PATHOGEN 子菜单 —— 多功能伪感染入口
	sub, _, _ := pCreatePopupMenu.Call()
	pAppendMenu.Call(sub, mfString, idPathTray, uintptr(unsafe.Pointer(utf16Ptr("[+] 一键美化 · 托盘刷屏"))))
	pAppendMenu.Call(sub, mfString, idPathDesktop, uintptr(unsafe.Pointer(utf16Ptr("[+] 桌面图标感染 (需授权)"))))
	pAppendMenu.Call(sub, mfString, idPathRansom, uintptr(unsafe.Pointer(utf16Ptr("[+] 勒索信弹窗"))))
	pAppendMenu.Call(sub, mfString, idPathUpdate, uintptr(unsafe.Pointer(utf16Ptr("[+] 假系统更新"))))
	pAppendMenu.Call(sub, mfString, idPathFormat, uintptr(unsafe.Pointer(utf16Ptr("[+] 假磁盘格式化"))))
	pAppendMenu.Call(sub, mfString, idPathAV, uintptr(unsafe.Pointer(utf16Ptr("[+] 假杀毒扫描"))))
	pAppendMenu.Call(sub, mfString, idPathProcs, uintptr(unsafe.Pointer(utf16Ptr("[+] 假感染进程"))))
	pAppendMenu.Call(sub, mfString, idPathCountdown, uintptr(unsafe.Pointer(utf16Ptr("[+] 假关机倒计时"))))
	pAppendMenu.Call(sub, mfString, idPathKeyWarn, uintptr(unsafe.Pointer(utf16Ptr("[+] 按键警告 (按任意键)"))))
	pAppendMenu.Call(sub, mfString, idPathBanner, uintptr(unsafe.Pointer(utf16Ptr("[+] 全屏感染横幅"))))
	pAppendMenu.Call(sub, mfSeparator, 0, 0)
	pAppendMenu.Call(sub, mfString, idPathClear, uintptr(unsafe.Pointer(utf16Ptr("[!] 清除全部感染 (F12 / Ctrl+Shift+F12)"))))
	// MF_POPUP 时 uIDNewItem 传的是子菜单句柄
	pAppendMenu.Call(menu, mfPopup|mfString, sub, uintptr(unsafe.Pointer(utf16Ptr("PATHOGEN // 伪感染"))))

	pAppendMenu.Call(menu, mfSeparator, 0, 0)
	pAppendMenu.Call(menu, mfString, idPanic, uintptr(unsafe.Pointer(utf16Ptr("[!] 紧急制动"))))
	pAppendMenu.Call(menu, mfString, idExit, uintptr(unsafe.Pointer(utf16Ptr("退出"))))

	// TrackPopupMenu 要求目标窗口在前台，否则菜单可能不消失。
	pSetForeground.Call(hwnd)
	pTrackPopupMenu.Call(menu, tpmLeftAlign|tpmRightButton,
		uintptr(pt.X), uintptr(pt.Y), 0, hwnd, 0)
	pDestroyMenu.Call(menu)
}

// RunTray 启动托盘并进入消息循环，直到收到 WM_QUIT。
// 注意：Windows 要求创建窗口的线程和取消息的线程是同一个，
// 所以这里必须 LockOSThread，否则 Go 运行时可能把 goroutine 换到别的线程上。
// waitForInterrupt 在托盘不可用时保持进程存活，直到用户按 Ctrl+C。
func waitForInterrupt(engine *Engine) {
	c := make(chan os.Signal, 1)
	signal.Notify(c, os.Interrupt)
	<-c
	engine.Panic()
}

func RunTray(engine *Engine, port int) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	trayEngine = engine
	trayPort = port

	hInst, _, _ := pGetModuleHandle.Call(0)
	trayClassName = utf16Ptr("PANDORA_CHAOS_TRAY_CLASS")
	wndProc := syscall.NewCallback(trayWndProc)

	wc := wndClassExW{
		cbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
		style:         csHRedraw | csVRedraw,
		lpfnWndProc:   wndProc,
		hInstance:     syscall.Handle(hInst),
		lpszClassName: trayClassName,
	}
	regRet, _, _ := pRegisterClassEx.Call(uintptr(unsafe.Pointer(&wc)))
	if regRet == 0 {
		fmt.Println("[WARN] RegisterClassEx 失败，托盘可能不可用")
	}

	hwnd, _, _ := pCreateWindowEx.Call(
		0,
		uintptr(unsafe.Pointer(trayClassName)),
		uintptr(unsafe.Pointer(utf16Ptr("PANDORA Chaos Console"))),
		wsOverlapped,
		0, 0, 0, 0,
		0, 0, hInst, 0,
	)
	if hwnd == 0 {
		// 无桌面/服务环境下可能建不出窗口。此时不能让进程直接退出，
		// 否则控制面板也跟着没了。退化成"控制台常驻 + Ctrl+C 退出"。
		fmt.Println("[WARN] 创建隐藏窗口失败，托盘不可用；控制面板继续运行，按 Ctrl+C 退出")
		waitForInterrupt(engine)
		return
	}

	// 暴露给 PATHOGEN：刷托盘图标和覆盖层消息都依赖这个句柄
	trayHwnd = syscall.Handle(hwnd)

	hIcon, _, _ := pLoadIcon.Call(0, idiExclamation)

	nid := notifyIconDataW{
		cbSize:           uint32(unsafe.Sizeof(notifyIconDataW{})),
		hwnd:             syscall.Handle(hwnd),
		uID:              1,
		uFlags:           nifMessage | nifIcon | nifTip,
		uCallbackMessage: wmTrayIcon,
		hIcon:            syscall.Handle(hIcon),
	}
	copy(nid.szTip[:], utf16Slice("PANDORA · 混沌控制台"))

	if ret, _, _ := pShellNotifyIcon.Call(nimAdd, uintptr(unsafe.Pointer(&nid))); ret == 0 {
		fmt.Println("[WARN] 托盘图标添加失败（Shell_NotifyIcon 返回 0）")
	} else {
		fmt.Println("[OK] 托盘图标已就绪：右键菜单 / 双击打开控制台")
	}

	// 注册全局热键：Ctrl+Shift+Alt+P 紧急制动 / F12 清除感染 / Ctrl+Shift+Alt+X 切换刷屏
	hotkeys := []struct {
		id    uintptr
		mods  uintptr
		vk    uintptr
		label string
	}{
		{1, modControl | modShift | modAlt | modNoRepeat, vkP, "Ctrl+Shift+Alt+P 紧急制动"},
		{2, modNoRepeat, vkF12, "F12 清除全部感染"},
		{3, modControl | modShift | modAlt | modNoRepeat, vkX, "Ctrl+Shift+Alt+X 切换托盘刷屏"},
		// F12 常被浏览器/游戏/调试器占用，多注册一个备用组合
		{4, modControl | modShift | modNoRepeat, vkF12, "Ctrl+Shift+F12 清除全部感染"},
	}
	for _, hk := range hotkeys {
		if ret, _, _ := pRegisterHotKey.Call(hwnd, hk.id, hk.mods, hk.vk); ret == 0 {
			fmt.Println("[WARN] 热键注册失败（可能被占用）：" + hk.label)
		} else {
			fmt.Println("[OK] 全局热键已注册：" + hk.label)
		}
	}

	// 经典 Win32 消息泵
	var m msg
	for {
		ret, _, _ := pGetMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(ret) <= 0 {
			break // 0 = WM_QUIT, -1 = 错误
		}
		pTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		pDispatchMessage.Call(uintptr(unsafe.Pointer(&m)))
	}

	// 清理：注销热键、删除图标、销毁覆盖层，然后执行紧急制动。
	pUnregisterHotKey.Call(hwnd, 1)
	pUnregisterHotKey.Call(hwnd, 2)
	pUnregisterHotKey.Call(hwnd, 3)
	pUnregisterHotKey.Call(hwnd, 4)
	pShellNotifyIcon.Call(nimDelete, uintptr(unsafe.Pointer(&nid)))
	destroyOverlay()
	if pathogenPlatform != nil {
		_ = pathogenPlatform.ClearTrayIcons()
	}
	engine.Panic()
	fmt.Println("[*] 已退出，全部效果已复位")
}
