# PANDORA // 潘多拉混沌控制台

> 一键把电脑"送走"的整活工具 —— 但真的无害。
>
> 系统托盘常驻 + 本地控制面板，八个抽象按钮，一个红色紧急制动。

---

## [!] 免责声明（请先读完再往下）

**本工具仅用于你自己的设备，或你已获得明确授权的测试环境。**

- 严禁在生产服务器、共享主机、他人设备上运行。
- 严禁用于任何未经授权的场合。由此产生的任何后果由使用者自行承担，作者不承担任何责任。
- 本项目**不提供**真正杀死系统关键进程、真正触发内核蓝屏、无上限硬件压力测试的能力。
  那些行为会丢失数据、损坏文件系统、甚至烧坏硬件 —— 那不是恶搞，是事故。
- 本项目所有效果都是**模拟的、限时的、可逆的**，并且带硬编码的安全上限。
- 程序只监听 `127.0.0.1`，不对外网卡开放，不写注册表，不设自启动，不联网外传任何数据。

一句话：**这是玩具，不是攻击工具。拿去整活可以，拿去搞别人不行。**

---

## 它到底能干什么

| # | 效果 | 实际行为 | 安全边界 |
|---|------|----------|----------|
| 01 | 模拟蓝屏 | 全屏蓝底白字 + 假 STOP 错误码，点击即恢复 | 最长 20s；没有杀任何进程 |
| 02 | CPU 烤机 | 起 goroutine 跑 xorshift64* 真计算 | 最多 8 线程、30 秒，到点自动停 |
| 03 | 内存气球 | 分配内存并逐页触碰，制造占用 | 最大 256 MB、20 秒，到点释放并触发 GC |
| 04 | 屏幕故障 | 前端 CSS 反色 / 位移 / 色相抖动 | 最长 20s，纯视觉 |
| 05 | 乱码洪流 | 全屏滚动随机字符 | 最长 20s，纯视觉 |
| 06 | 弹窗群 | DOM 弹窗，带抽象文案 | 最多 10 个，可一键清空 |
| 07 | 假错误框 | 仿 Windows 系统错误对话框 | 纯 DOM，12 秒后消失 |
| 08 | 随机混沌 | 上面几个效果随机穿插 | 最长 60 秒，到点全部平息 |

另外还有一个**系统体检**面板，实时显示 CPU 核数、goroutine 数、堆内存、烤机累加值。

---

## 编译

需要 Go 1.21 及以上。**零第三方依赖，完全离线可编译** —— 托盘是直接调 `user32.dll` / `shell32.dll` 实现的，不用去拉什么 systray 库。

```bash
cd E:/PANDORA
go build -trimpath -ldflags "-s -w" -o Pandora.exe .
```

Windows 下也可以直接双击 `build.bat`。

跨平台也行（非 Windows 会退化成"控制台常驻 + Ctrl+C 退出"，没有托盘）：

```bash
GOOS=linux GOARCH=amd64 go build -o pandora .
```

---

## 运行

```bash
Pandora.exe
```

默认监听 `127.0.0.1:17890` 并自动打开浏览器。换端口：

```bash
Pandora.exe -port 17891
```

不想自动开浏览器：

```bash
Pandora.exe -no-browser
```

---

## 三种制动方式（重要）

整活翻车时，随便用哪个都能立刻恢复：

1. **托盘右键菜单 → `[!] 紧急制动`**
2. **全局热键 `Ctrl + Shift + Alt + P`** —— 浏览器关掉也有效
3. **控制面板顶部红色大按钮**

退出托盘时程序会自动执行一次紧急制动，不会留下"效果还在跑但窗口没了"的烂摊子。

---

## HTTP 接口（方便你自己写脚本整活）

所有写操作都是 `POST`，读操作是 `GET`。

```
GET  /                                   控制面板页面
GET  /api/status                         当前状态 + 操作日志
GET  /api/sysinfo                        运行时信息

POST /api/trigger?effect=bsod&seconds=8&code=0x0000007B
POST /api/trigger?effect=bake&seconds=15&workers=4
POST /api/trigger?effect=balloon&mb=128&seconds=10
POST /api/trigger?effect=glitch&seconds=5
POST /api/trigger?effect=gibberish&seconds=6
POST /api/trigger?effect=popup&count=4
POST /api/trigger?effect=fakeerr&code=0x80070005
POST /api/trigger?effect=chaos&seconds=30

POST /api/stop?effect=bsod               停单个效果
POST /api/panic                          全部停止
```

传超范围的参数不会被拒绝 —— 会被**夹到硬上限**。比如 `workers=9999` 实际只会起 8 个线程。

---

## 目录结构

```
PANDORA/
├── main.go              入口：绑定端口、启动服务、进入托盘循环
├── engine.go            效果状态机 + 全部安全护栏（核心）
├── server.go            内置 HTTP 服务与 API 路由
├── tray_windows.go      纯 Win32 syscall 实现的系统托盘 + 全局热键
├── tray_other.go        非 Windows 平台的降级实现
├── web/index.html       控制面板（go:embed 编译进二进制）
├── build.bat            一键构建脚本
├── LICENSE              MIT
└── README.md             本文件
```

代码里写了大量中文注释，尤其 `engine.go` 和 `tray_windows.go`，适合当 Win32 ABI 和并发状态机的教学样例看。

---

## 设计取舍

**为什么不真杀系统进程？**
Windows 上强杀 `csrss.exe` / `wininit.exe` 会触发内核级 BSOD，未保存数据直接丢失，严重时损坏文件系统。模拟蓝屏的视觉效果几乎一样，但可以随时点一下就回来 —— 这才是"无害恶搞"。

**为什么不用第三方托盘库？**
一是这台机器网络代理不通，拉不到依赖；二是直接调 Win32 API 才能看清托盘图标、消息泵、右键菜单到底怎么运转。宁可多写两百行，也要能离线编译、能看懂每一行在干什么。

**为什么所有参数都要 clamp？**
因为"无害"不能靠自觉。把上限写死在代码里，就算有人手滑输入 `workers=999999`，最坏也只是跑 8 个线程 30 秒。安全边界必须是代码级的，不是文档级的。

---

## 许可证

MIT —— 见 [LICENSE](LICENSE)。随便改，但别拿去干坏事。
