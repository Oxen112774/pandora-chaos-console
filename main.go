package main

// main.go —— 程序入口
//
// 启动顺序：
//   1. 绑定本地回环端口（绑不上就直接报错退出，避免"以为起来了其实没起来"）
//   2. 启动内置 HTTP 控制面板
//   3. 自动拉起浏览器
//   4. 进入托盘消息循环（阻塞）
//
// 只有 HTTP 服务监听 127.0.0.1，不对外网卡开放，也不做任何外传。

import (
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
)

func main() {
	port := flag.Int("port", 17890, "控制面板监听端口（仅绑定 127.0.0.1）")
	noBrowser := flag.Bool("no-browser", false, "不自动打开浏览器")
	flag.Parse()

	engine := NewEngine()

	// 先绑定端口，失败就立刻退出，不要让托盘"假装"启动成功。
	addr := fmt.Sprintf("127.0.0.1:%d", *port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[FAIL] 无法监听 %s: %v\n", addr, err)
		fmt.Fprintln(os.Stderr, "[HINT] 换个端口试试：-port 17891")
		os.Exit(1)
	}

	server := NewServer(engine)
	go func() {
		if err := server.Start(ln); err != nil {
			fmt.Fprintf(os.Stderr, "[FAIL] 控制面板异常退出: %v\n", err)
			engine.Panic()
		}
	}()

	url := fmt.Sprintf("http://127.0.0.1:%d/", *port)
	fmt.Println("============================================")
	fmt.Println("  PANDORA // CHAOS CONSOLE  v" + engine.version)
	fmt.Println("============================================")
	fmt.Println("[*] 控制面板: " + url)
	fmt.Println("[*] 紧急制动: 托盘菜单 / Ctrl+Shift+Alt+P / 控制台红色按钮")
	fmt.Println("[*] 退出托盘时会自动执行紧急制动")
	fmt.Println("============================================")

	if !*noBrowser {
		go openBrowser(url)
	}

	// RunTray 在不同平台有不同实现：Windows 走真正的系统托盘，
	// 其他平台退化为"控制台常驻 + Ctrl+C 退出"。
	RunTray(engine, *port)
}

// openBrowser 用系统默认浏览器打开控制面板。
func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "[WARN] 自动打开浏览器失败: %v，请手动访问 %s\n", err, url)
	}
}
