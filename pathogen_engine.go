package main

// pathogen_engine.go —— PATHOGEN 伪感染套件的跨平台核心
//
// 这一层不碰任何 Win32 API，只做三件事：
//   1. 保存配置与运行状态
//   2. 拦截危险/过度操作（冷却、幂等、上限、显式授权）
//   3. 监控资源并在超限时自动降级
//
// 真正的托盘刷图标、桌面覆盖层由 pathogen_windows.go 实现，
// 非 Windows 平台由 pathogen_other.go 提供空实现。
//
// 安全底线（写在代码里，不是写在文档里）：
//   - 桌面"图标全变 360"是透明覆盖层，绝不修改桌面上任何真实文件
//   - 托盘图标数、效果时长都有硬上限，外部参数只能夹到范围内
//   - F12 / Ctrl+Shift+Alt+P 全局强制清除，浏览器关掉也有效

import (
	"fmt"
	"runtime"
	"sync"
	"time"
)

// ===================== 硬编码护栏 =====================
// 这些是绝对上限，配置文件和 HTTP 参数都突破不了。
const (
	absMaxTrayIcons = 80  // 托盘图标绝对上限
	absMaxDuration  = 120 // 单个效果绝对最长秒数
	absMinCooldown  = 1   // 冷却最短 1 秒
	absMaxCooldown  = 30  // 冷却最长 30 秒
)

// PathogenConfig 是高级选项面板里用户可以调的参数。
type PathogenConfig struct {
	MaxTrayIcons int    `json:"max_tray_icons"` // 托盘刷屏数量上限（默认 24）
	MaxDuration  int    `json:"max_duration"`   // 单个效果最长秒数（默认 60）
	CooldownSec  int    `json:"cooldown_sec"`   // 两次触发最小间隔（默认 2）
	AllowDesktop bool   `json:"allow_desktop"`  // 是否允许桌面覆盖层（默认 false）
	AutoDegrade  bool   `json:"auto_degrade"`   // 是否开启资源监控自动降级（默认 true）
	DegradeMemMB uint64 `json:"degrade_mem_mb"` // 堆内存超过该值自动降级（默认 400MB）
}

// DefaultPathogenConfig 返回保守的默认配置。
func DefaultPathogenConfig() PathogenConfig {
	return PathogenConfig{
		MaxTrayIcons: 24,
		MaxDuration:  60,
		CooldownSec:  2,
		AllowDesktop: false, // 危险功能默认关闭，必须用户显式打开
		AutoDegrade:  true,
		DegradeMemMB: 400,
	}
}

// clampConfig 把配置夹进安全范围。配置只能调"松紧"，不能突破硬上限。
func clampConfig(c PathogenConfig) PathogenConfig {
	if c.MaxTrayIcons < 1 {
		c.MaxTrayIcons = 1
	}
	if c.MaxTrayIcons > absMaxTrayIcons {
		c.MaxTrayIcons = absMaxTrayIcons
	}
	if c.MaxDuration < 1 {
		c.MaxDuration = 1
	}
	if c.MaxDuration > absMaxDuration {
		c.MaxDuration = absMaxDuration
	}
	if c.CooldownSec < absMinCooldown {
		c.CooldownSec = absMinCooldown
	}
	if c.CooldownSec > absMaxCooldown {
		c.CooldownSec = absMaxCooldown
	}
	if c.DegradeMemMB < 100 {
		c.DegradeMemMB = 100
	}
	if c.DegradeMemMB > 4096 {
		c.DegradeMemMB = 4096
	}
	return c
}

// PathogenCaps 描述当前平台支持哪些能力，前端据此禁用不支持的按钮。
type PathogenCaps struct {
	TrayIcons      bool `json:"tray_icons"`
	DesktopOverlay bool `json:"desktop_overlay"`
	GlobalHotkey   bool `json:"global_hotkey"`
}

// PathogenPlatform 是平台相关动作的接口。
// Windows 实现真正刷托盘图标和分层窗口；其他平台提供空实现。
type PathogenPlatform interface {
	SpawnTrayIcons(n int) (int, error) // 返回实际创建数量
	ClearTrayIcons() error
	ShowDesktopOverlay() error
	HideDesktopOverlay() error
	Caps() PathogenCaps
	Supports(name string) bool
}

// pathogenPlatform 由平台文件在 init() 中注册具体实现。
var pathogenPlatform PathogenPlatform

// PathogenStatus 供前端轮询。
type PathogenStatus struct {
	Active      map[string]bool   `json:"active"`
	Params      map[string]string `json:"params"`
	Config      PathogenConfig    `json:"config"`
	Caps        PathogenCaps      `json:"caps"`
	TrayIcons   int               `json:"tray_icons"`
	LastBlocked string            `json:"last_blocked"`
}

// Pathogen 管理全部伪感染效果。
type Pathogen struct {
	mu          sync.Mutex
	eng         *Engine
	platform    PathogenPlatform
	config      PathogenConfig
	active      map[string]bool
	params      map[string]string
	lastTrigger time.Time
	lastBlocked string
	trayIcons   int
	stopMonitor chan struct{}
}

// 全部伪感染效果的唯一标识。前缀 p_ 便于和基础效果区分。
var pathogenEffects = []string{
	"p_tray",      // 托盘刷屏（一键美化）
	"p_desktop",   // 桌面图标覆盖层
	"p_ransom",    // 勒索信
	"p_update",    // 假系统更新
	"p_format",    // 假磁盘格式化
	"p_av",        // 假杀毒扫描
	"p_procs",     // 假感染进程列表
	"p_countdown", // 假关机倒计时
	"p_keywarn",   // 键盘警告（按某键触发）
	"p_banner",    // 全屏感染横幅
}

// 360 全家桶风格的名字，托盘刷屏和桌面覆盖层共用。
var pathogenIconNames = []string{
	"360安全卫士", "360杀毒", "360安全浏览器", "360驱动大师",
	"360压缩", "360壁纸", "系统修复", "病毒查杀",
	"实时监控", "木马防火墙", "漏洞扫描", "垃圾清理",
	"开机加速", "网络体检", "文件粉碎", "系统急救箱",
}

func NewPathogen(eng *Engine, platform PathogenPlatform) *Pathogen {
	p := &Pathogen{
		eng:         eng,
		platform:    platform,
		config:      DefaultPathogenConfig(),
		active:      make(map[string]bool),
		params:      make(map[string]string),
		stopMonitor: make(chan struct{}),
	}
	go p.monitorLoop()
	return p
}

// Config 返回当前配置副本。
func (p *Pathogen) Config() PathogenConfig {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.config
}

// SetConfig 更新配置并立即夹到安全范围。
func (p *Pathogen) SetConfig(c PathogenConfig) PathogenConfig {
	c = clampConfig(c)
	p.mu.Lock()
	p.config = c
	p.mu.Unlock()
	if p.eng != nil {
		p.eng.logLocked("[PATHOGEN] 高级选项：图标≤%d / 时长≤%ds / 冷却%ds / 桌面层=%v / 自动降级=%v",
			c.MaxTrayIcons, c.MaxDuration, c.CooldownSec, c.AllowDesktop, c.AutoDegrade)
	}
	return c
}

// Status 返回状态快照。
func (p *Pathogen) Status() PathogenStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	active := make(map[string]bool, len(p.active))
	for k, v := range p.active {
		active[k] = v
	}
	params := make(map[string]string, len(p.params))
	for k, v := range p.params {
		params[k] = v
	}
	caps := PathogenCaps{}
	if p.platform != nil {
		caps = p.platform.Caps()
	}
	return PathogenStatus{
		Active:      active,
		Params:      params,
		Config:      p.config,
		Caps:        caps,
		TrayIcons:   p.trayIcons,
		LastBlocked: p.lastBlocked,
	}
}

// Trigger 尝试触发一个伪感染效果。
// 返回 (是否被拦截, 说明)。前端可以用说明提示"为什么没反应"。
func (p *Pathogen) Trigger(name string, seconds int, count int) (bool, string) {
	p.mu.Lock()

	// 拦截 1：未知效果
	known := false
	for _, e := range pathogenEffects {
		if e == name {
			known = true
			break
		}
	}
	if !known {
		p.mu.Unlock()
		return true, "未知效果: " + name
	}

	// 拦截 2：桌面覆盖层需要显式授权（安全底线）
	if name == "p_desktop" && !p.config.AllowDesktop {
		p.lastBlocked = "桌面覆盖层被拦截：请先在高级选项中开启"
		p.mu.Unlock()
		return true, p.lastBlocked
	}

	// 拦截 3：平台能力
	if p.platform != nil && !p.platform.Supports(name) {
		p.lastBlocked = "当前平台不支持该效果"
		p.mu.Unlock()
		return true, p.lastBlocked
	}

	// 拦截 4：幂等 —— 已在运行的效果不重复触发，防止叠加刷爆
	if p.active[name] {
		p.lastBlocked = "效果已在运行中，已拦截重复触发"
		p.mu.Unlock()
		return true, p.lastBlocked
	}

	// 拦截 5：冷却时间（所有效果都生效）
	if time.Since(p.lastTrigger) < time.Duration(p.config.CooldownSec)*time.Second {
		p.lastBlocked = fmt.Sprintf("冷却中：请等待 %ds", p.config.CooldownSec)
		p.mu.Unlock()
		return true, p.lastBlocked
	}

	// 参数夹到配置上限
	if seconds < 1 {
		seconds = 8
	}
	if seconds > p.config.MaxDuration {
		seconds = p.config.MaxDuration
	}
	if count < 1 {
		count = 1
	}
	if count > p.config.MaxTrayIcons {
		count = p.config.MaxTrayIcons
	}

	p.lastTrigger = time.Now()
	p.lastBlocked = ""
	p.active[name] = true
	p.params[name] = fmt.Sprintf("%ds", seconds)
	cfg := p.config
	p.mu.Unlock()

	if p.eng != nil {
		p.eng.logLocked("[PATHOGEN] 触发 %s（%ds，上限图标%d）", name, seconds, cfg.MaxTrayIcons)
	}

	// 平台侧动作：刷托盘图标 / 显示覆盖层。失败要回滚状态。
	if p.platform != nil {
		switch name {
		case "p_tray":
			n, err := p.platform.SpawnTrayIcons(count)
			if err != nil {
				p.forceClear(name, "托盘图标创建失败: "+err.Error())
				return true, p.lastBlocked
			}
			p.mu.Lock()
			p.trayIcons = n
			p.params[name] = fmt.Sprintf("%d 个图标 / %ds", n, seconds)
			p.mu.Unlock()
		case "p_desktop":
			if err := p.platform.ShowDesktopOverlay(); err != nil {
				p.forceClear(name, "桌面覆盖层创建失败: "+err.Error())
				return true, p.lastBlocked
			}
		}
	}

	// 自动到期恢复
	time.AfterFunc(time.Duration(seconds)*time.Second, func() {
		p.Stop(name)
	})
	return false, "ok"
}

// Stop 停止单个效果：先清平台资源，再清状态。
func (p *Pathogen) Stop(name string) {
	p.mu.Lock()
	if !p.active[name] {
		p.mu.Unlock()
		return
	}
	delete(p.active, name)
	delete(p.params, name)
	p.mu.Unlock()

	if p.platform != nil {
		switch name {
		case "p_tray":
			_ = p.platform.ClearTrayIcons()
		case "p_desktop":
			_ = p.platform.HideDesktopOverlay()
		}
	}

	p.mu.Lock()
	if name == "p_tray" {
		p.trayIcons = 0
	}
	p.mu.Unlock()

	if p.eng != nil {
		p.eng.logLocked("[PATHOGEN] %s 已停止", name)
	}
}

// forceClear 用于平台动作失败时回滚状态。
func (p *Pathogen) forceClear(name, reason string) {
	p.mu.Lock()
	delete(p.active, name)
	delete(p.params, name)
	p.lastBlocked = reason
	p.mu.Unlock()
}

// ClearAll 清除全部伪感染效果，供 F12 / Ctrl+Shift+Alt+P / 退出时调用。
func (p *Pathogen) ClearAll() {
	p.mu.Lock()
	names := make([]string, 0, len(p.active))
	for name := range p.active {
		names = append(names, name)
	}
	p.mu.Unlock()
	for _, name := range names {
		p.Stop(name)
	}
}

// monitorLoop 资源监控：图标数或内存超阈值时自动降级。
// 这是"防止自己过度把电脑真卡死"的最后一道保险。
func (p *Pathogen) monitorLoop() {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-p.stopMonitor:
			return
		case <-ticker.C:
			p.mu.Lock()
			auto := p.config.AutoDegrade
			memLimit := p.config.DegradeMemMB
			icons := p.trayIcons
			p.mu.Unlock()

			if !auto || icons == 0 {
				continue
			}

			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			heapMB := m.HeapAlloc / 1024 / 1024

			if icons > absMaxTrayIcons/2 || heapMB > memLimit {
				if p.eng != nil {
					p.eng.logLocked("[PATHOGEN] 自动降级：图标%d / 堆内存%dMB，已清理托盘群", icons, heapMB)
				}
				p.Stop("p_tray")
			}
		}
	}
}

// Close 停止监控 goroutine 并清理全部效果。
func (p *Pathogen) Close() {
	select {
	case <-p.stopMonitor:
	default:
		close(p.stopMonitor)
	}
	p.ClearAll()
}
