//go:build !windows

package main

// tray_other.go —— 非 Windows 平台的降级实现
//
// Linux / macOS 上没有托盘（要托盘就得引入第三方库或对应桌面环境的 API），
// 这里退化成"控制台常驻 + Ctrl+C 安全退出"，保证程序在任何平台都能编译运行。

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

func RunTray(engine *Engine, port int) {
	fmt.Printf("[*] 非 Windows 平台：托盘不可用。控制面板 http://127.0.0.1:%d/\n", port)
	fmt.Println("[*] 按 Ctrl+C 退出（退出时自动紧急制动）")

	c := make(chan os.Signal, 1)
	signal.Notify(c, os.Interrupt, syscall.SIGTERM)
	<-c

	engine.Panic()
	fmt.Println("[*] 已退出，全部效果已复位")
}
