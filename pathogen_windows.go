//go:build windows

package main

// pathogen_windows.go —— PATHOGEN 的 Win32 实现
//
// 两个核心动作：
//   1. 托盘图标群：Shell_NotifyIcon 批量添加/删除，图标从 shell32.dll 提取
//   2. 桌面覆盖层：WS_EX_LAYERED + WS_EX_TRANSPARENT 分层窗口，
//      用 GDI 画满屏假 360 图标和名字 —— 鼠标完全穿透，不碰桌面任何真实文件
//
// 关键线程约束：CreateWindowEx 必须在有消息循环的线程上调用。
// HTTP 请求跑在别的 goroutine，所以覆盖层的创建/销毁通过 PostMessage
// 交给主托盘线程执行，避免"窗口建了但 WM_PAINT 永远不来"的坑。

import (
	"fmt"
	"syscall"
	"unsafe"
)

const (
	overlayClassName = "PANDORA_PATHOGEN_OVERLAY_CLASS"

	wmPathogenShowOverlay = wmUser + 2
	wmPathogenHideOverlay = wmUser + 3

	wmPaint = 0x000F

	wsExLayered     = 0x00080000
	wsExTransparent = 0x00000020
	wsExTopmost     = 0x00000008
	wsExNoActivate  = 0x08000000
	wsPopup         = 0x80000000

	lwaAlpha   = 0x00000002
	swShow     = 5
	smCxScreen = 0
	smCyScreen = 1

	diNormal      = 0x0003
	bkTransparent = 1

	traySwarmBaseID = 1000 // 避开主托盘图标的 ID=1
)

var (
	gdi32 = syscall.NewLazyDLL("gdi32.dll")

	pExtractIconEx              = shell32.NewProc("ExtractIconExW")
	pSetLayeredWindowAttributes = user32.NewProc("SetLayeredWindowAttributes")
	pGetSystemMetrics           = user32.NewProc("GetSystemMetrics")
	pBeginPaint                 = user32.NewProc("BeginPaint")
	pEndPaint                   = user32.NewProc("EndPaint")
	pDrawIconEx                 = user32.NewProc("DrawIconEx")
	pTextOut                    = gdi32.NewProc("TextOutW") // 注意：TextOutW 属于 gdi32，不是 user32
	pSetTextColor               = gdi32.NewProc("SetTextColor")
	pSetBkMode                  = gdi32.NewProc("SetBkMode")
	pInvalidateRect             = user32.NewProc("InvalidateRect")
	pDestroyWindow              = user32.NewProc("DestroyWindow")
	pDestroyIcon                = user32.NewProc("DestroyIcon")
	pShowWindow                 = user32.NewProc("ShowWindow")
	pPostMessage                = user32.NewProc("PostMessageW")
)

type rect struct {
	Left   int32
	Top    int32
	Right  int32
	Bottom int32
}

type paintStruct struct {
	hdc         syscall.Handle
	fErase      int32
	rcPaint     rect
	fRestore    int32
	fIncUpdate  int32
	rgbReserved [32]byte
}

var (
	// 由 tray_windows.go 在窗口创建成功后赋值
	trayHwnd syscall.Handle

	swarmNIDs  []notifyIconDataW
	swarmIcons []syscall.Handle

	overlayHwnd syscall.Handle
	overlayProc uintptr
)

type winPathogen struct{}

// init 把 Windows 实现注册为全局平台。
func init() { pathogenPlatform = &winPathogen{} }

func (w *winPathogen) Caps() PathogenCaps {
	return PathogenCaps{TrayIcons: true, DesktopOverlay: true, GlobalHotkey: true}
}

func (w *winPathogen) Supports(name string) bool {
	// 所有效果在 Windows 上都支持；桌面层仍需配置显式授权。
	return true
}

// getIcon 从 shell32.dll 提取一个系统图标，失败时回退到系统警告图标。
// 用系统图标而不是打包图片，是为了保持"单 exe、零附带资源"。
func getIcon(index int) syscall.Handle {
	var hLarge syscall.Handle
	ret, _, _ := pExtractIconEx.Call(
		uintptr(unsafe.Pointer(utf16Ptr("shell32.dll"))),
		uintptr(index%40), // shell32.dll 图标序号循环
		uintptr(unsafe.Pointer(&hLarge)),
		0,
		1,
	)
	if ret > 0 && hLarge != 0 {
		return hLarge
	}
	h, _, _ := pLoadIcon.Call(0, idiExclamation)
	return syscall.Handle(h)
}

// SpawnTrayIcons 批量创建托盘图标。每个图标有独立 uID 和 360 风格提示文字。
// 单个创建失败只跳过、不中断，这是兼容性处理：不同 Windows 版本托盘容量不同。
func (w *winPathogen) SpawnTrayIcons(n int) (int, error) {
	if n < 1 {
		n = 1
	}
	if n > absMaxTrayIcons {
		n = absMaxTrayIcons
	}
	w.ClearTrayIcons()

	if trayHwnd == 0 {
		return 0, fmt.Errorf("托盘窗口未就绪")
	}

	created := 0
	for i := 0; i < n; i++ {
		hIcon := getIcon(i + 3)
		nid := notifyIconDataW{
			cbSize:           uint32(unsafe.Sizeof(notifyIconDataW{})),
			hwnd:             trayHwnd,
			uID:              uint32(traySwarmBaseID + i),
			uFlags:           nifMessage | nifIcon | nifTip,
			uCallbackMessage: wmTrayIcon,
			hIcon:            hIcon,
		}
		copy(nid.szTip[:], utf16Slice(pathogenIconNames[i%len(pathogenIconNames)]))
		ret, _, _ := pShellNotifyIcon.Call(nimAdd, uintptr(unsafe.Pointer(&nid)))
		if ret != 0 {
			swarmNIDs = append(swarmNIDs, nid)
			swarmIcons = append(swarmIcons, hIcon)
			created++
		} else {
			// 创建失败就销毁图标句柄，避免资源泄漏。
			pDestroyIcon.Call(uintptr(hIcon))
		}
	}
	if created == 0 {
		return 0, fmt.Errorf("所有图标均创建失败（托盘可能被系统限制）")
	}
	return created, nil
}

// ClearTrayIcons 逐个删除托盘图标并释放图标句柄。
func (w *winPathogen) ClearTrayIcons() error {
	for _, nid := range swarmNIDs {
		tmp := nid // 取地址需要可写的副本
		pShellNotifyIcon.Call(nimDelete, uintptr(unsafe.Pointer(&tmp)))
	}
	for _, h := range swarmIcons {
		pDestroyIcon.Call(uintptr(h))
	}
	swarmNIDs = nil
	swarmIcons = nil
	return nil
}

// ShowDesktopOverlay 通过消息通知主线程建覆盖层（不能直接跨线程建窗）。
func (w *winPathogen) ShowDesktopOverlay() error {
	if trayHwnd == 0 {
		return fmt.Errorf("托盘窗口未就绪")
	}
	ret, _, _ := pPostMessage.Call(uintptr(trayHwnd), wmPathogenShowOverlay, 0, 0)
	if ret == 0 {
		return fmt.Errorf("无法投递覆盖层创建消息")
	}
	return nil
}

// HideDesktopOverlay 通知主线程销毁覆盖层。
func (w *winPathogen) HideDesktopOverlay() error {
	if trayHwnd == 0 {
		return nil
	}
	pPostMessage.Call(uintptr(trayHwnd), wmPathogenHideOverlay, 0, 0)
	return nil
}

// createOverlay 在托盘线程上真正创建分层覆盖窗口。
func createOverlay() {
	if overlayHwnd != 0 {
		return
	}
	if overlayProc == 0 {
		overlayProc = syscall.NewCallback(overlayWndProc)
	}
	hInst, _, _ := pGetModuleHandle.Call(0)
	cls := utf16Ptr(overlayClassName)
	wc := wndClassExW{
		cbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
		style:         csHRedraw | csVRedraw,
		lpfnWndProc:   overlayProc,
		hInstance:     syscall.Handle(hInst),
		lpszClassName: cls,
	}
	pRegisterClassEx.Call(uintptr(unsafe.Pointer(&wc)))

	cx, _, _ := pGetSystemMetrics.Call(smCxScreen)
	cy, _, _ := pGetSystemMetrics.Call(smCyScreen)

	hwnd, _, _ := pCreateWindowEx.Call(
		wsExLayered|wsExTransparent|wsExTopmost|wsExNoActivate,
		uintptr(unsafe.Pointer(cls)),
		uintptr(unsafe.Pointer(utf16Ptr("PATHOGEN Desktop Overlay"))),
		wsPopup,
		0, 0, cx, cy,
		0, 0, hInst, 0,
	)
	if hwnd == 0 {
		fmt.Println("[WARN] PATHOGEN 桌面覆盖层创建失败")
		return
	}
	// 整体半透明 + 鼠标穿透：用户仍能正常点击桌面和任务栏
	pSetLayeredWindowAttributes.Call(hwnd, 0, 225, lwaAlpha)
	pShowWindow.Call(hwnd, swShow)
	overlayHwnd = syscall.Handle(hwnd)
	pInvalidateRect.Call(hwnd, 0, 1)
	fmt.Println("[OK] PATHOGEN 桌面覆盖层已启用（鼠标穿透，不修改任何文件）")
}

// destroyOverlay 在托盘线程上销毁覆盖窗口。
func destroyOverlay() {
	if overlayHwnd != 0 {
		pDestroyWindow.Call(uintptr(overlayHwnd))
		overlayHwnd = 0
	}
}

// overlayWndProc 覆盖层窗口过程：只处理绘制和销毁。
func overlayWndProc(hwnd uintptr, message uintptr, wParam uintptr, lParam uintptr) uintptr {
	// 窗口过程里任何未捕获的 panic 都会直接干掉整个进程。
	// 恶搞工具尤其不能因为画个图标就把用户的程序搞崩，这里兜一层。
	defer func() { _ = recover() }()

	switch uint32(message) {
	case wmPaint:
		var ps paintStruct
		pBeginPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
		drawFakeIcons(syscall.Handle(ps.hdc))
		pEndPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
		return 0
	case wmDestroy:
		overlayHwnd = 0
		return 0
	}
	ret, _, _ := pDefWindowProc.Call(hwnd, message, wParam, lParam)
	return ret
}

// drawFakeIcons 在覆盖层上按网格画假图标和名字。
func drawFakeIcons(hdc syscall.Handle) {
	cx, _, _ := pGetSystemMetrics.Call(smCxScreen)
	cols := int(cx / 130)
	if cols < 1 {
		cols = 1
	}
	pSetTextColor.Call(uintptr(hdc), 0x000000)
	pSetBkMode.Call(uintptr(hdc), bkTransparent)

	for i, name := range pathogenIconNames {
		x := (i%cols)*130 + 16
		y := (i/cols)*130 + 16
		h := getIcon(i)
		pDrawIconEx.Call(uintptr(hdc), uintptr(x), uintptr(y), uintptr(h), 48, 48, 0, 0, diNormal)
		pDestroyIcon.Call(uintptr(h))
		// 中文字符在 UTF-16 下多数是一个 code unit，len([]rune) 即字符数。
		n := len([]rune(name))
		pTextOut.Call(uintptr(hdc), uintptr(x), uintptr(y+52),
			uintptr(unsafe.Pointer(utf16Ptr(name))), uintptr(n))
	}
}
