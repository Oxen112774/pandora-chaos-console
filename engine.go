package main

// engine.go —— 效果引擎与安全护栏
//
// 这里集中管理所有"整活"效果的状态。核心设计原则只有一条：
//   任何效果都必须是【限时、限量、可逆】的，绝不碰真实系统进程和持久化配置。
//
// 为什么不用真的杀系统进程来"蓝屏"？
//   在 Windows 上强杀 csrss.exe / wininit.exe 会触发内核级 BSOD，
//   未保存的数据会直接丢失，严重时可损坏文件系统。那不是恶搞，是事故。
//   所以本项目用【全屏模拟蓝屏】达到同样的视觉效果，但随时可退出。

import (
	"fmt"
	"math/rand"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ===================== 硬编码安全上限 =====================
// 这些数字是"护栏"：无论 HTTP 参数传什么，都会被夹到范围内。
// 即使有人误操作、脚本写错、甚至故意乱调 API，也不会把机器真正搞坏。
const (
	maxBakeSeconds = 30  // CPU 烤机最长 30 秒
	maxBakeWorkers = 8   // CPU 烤机最多 8 个计算线程
	maxBalloonMB   = 256 // 内存气球最大 256 MB
	maxBalloonSec  = 20  // 内存气球最长 20 秒
	maxVisualSec   = 20  // 视觉特效最长 20 秒
	maxChaosSec    = 60  // 混沌模式最长 60 秒
)

// clamp 把 v 限制在 [lo, hi] 闭区间内。所有外部参数都要过这一关。
func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// ===================== 对外暴露的数据结构 =====================

// Status 是控制面板轮询用的状态快照。
type Status struct {
	Version   string            `json:"version"`
	StartedAt string            `json:"started_at"`
	UptimeSec int64             `json:"uptime_sec"`
	Active    map[string]bool   `json:"active"`
	Params    map[string]string `json:"params"`
	Events    []Event           `json:"events"`
	Burn      uint64            `json:"burn"`
}

// Event 是一条操作日志。
type Event struct {
	Time string `json:"time"`
	Text string `json:"text"`
}

// ===================== 引擎主体 =====================

// Engine 管理全部效果的状态与资源。
// 并发安全：除 atomic 计数器外，所有字段都在 mu 保护下访问。
type Engine struct {
	mu        sync.Mutex
	startedAt time.Time
	version   string

	active map[string]bool   // 效果是否正在运行
	params map[string]string // 效果参数的可读描述
	events []Event           // 最近 100 条操作日志

	pathogen *Pathogen // PATHOGEN 伪感染子系统（独立状态机）

	stopBake  chan struct{} // 关闭即通知烤机 goroutine 退出
	stopChaos chan struct{} // 关闭即通知混沌调度 goroutine 退出

	balloonMem []byte // 内存气球持有的引用，防止被 GC 提前回收

	gen map[string]uint64 // 每个效果的"代数"，防止旧定时器误停新效果

	burn uint64 // 烤机累加器，用原子操作更新，防止被编译器优化掉
}

func NewEngine() *Engine {
	e := &Engine{
		startedAt: time.Now(),
		version:   "1.0.0",
		active:    make(map[string]bool),
		params:    make(map[string]string),
		events:    make([]Event, 0, 64),
		gen:       make(map[string]uint64),
	}
	// 平台实现在各自文件的 init() 里注册，这里直接接入。
	e.pathogen = NewPathogen(e, pathogenPlatform)
	return e
}

// logLocked 写日志。调用者必须已持有 mu。
func (e *Engine) logLocked(format string, args ...interface{}) {
	e.events = append(e.events, Event{
		Time: time.Now().Format("15:04:05"),
		Text: fmt.Sprintf(format, args...),
	})
	if len(e.events) > 100 {
		e.events = e.events[len(e.events)-100:]
	}
}

// ---- PATHOGEN 便捷转发：让托盘/OpenAPI 不用直接持有 Pathogen 实例 ----

func (e *Engine) PathogenTrigger(name string, seconds int, count int) (bool, string) {
	if e.pathogen == nil {
		return true, "PATHOGEN 未初始化"
	}
	return e.pathogen.Trigger(name, seconds, count)
}

func (e *Engine) PathogenStop(name string) {
	if e.pathogen != nil {
		e.pathogen.Stop(name)
	}
}

func (e *Engine) PathogenClearAll() {
	if e.pathogen != nil {
		e.pathogen.ClearAll()
	}
}

func (e *Engine) PathogenActive(name string) bool {
	if e.pathogen == nil {
		return false
	}
	return e.pathogen.Status().Active[name]
}

func (e *Engine) PathogenStatus() PathogenStatus {
	if e.pathogen == nil {
		return PathogenStatus{
			Active: make(map[string]bool),
			Params: make(map[string]string),
			Config: DefaultPathogenConfig(),
		}
	}
	return e.pathogen.Status()
}

func (e *Engine) PathogenSetConfig(c PathogenConfig) PathogenConfig {
	if e.pathogen == nil {
		return c
	}
	return e.pathogen.SetConfig(c)
}

// Status 返回当前状态的深拷贝，供 HTTP 接口序列化。
func (e *Engine) Status() Status {
	e.mu.Lock()
	defer e.mu.Unlock()

	active := make(map[string]bool, len(e.active))
	for k, v := range e.active {
		active[k] = v
	}
	params := make(map[string]string, len(e.params))
	for k, v := range e.params {
		params[k] = v
	}
	events := make([]Event, len(e.events))
	copy(events, e.events)

	return Status{
		Version:   e.version,
		StartedAt: e.startedAt.Format("2006-01-02 15:04:05"),
		UptimeSec: int64(time.Since(e.startedAt).Seconds()),
		Active:    active,
		Params:    params,
		Events:    events,
		Burn:      atomic.LoadUint64(&e.burn),
	}
}

// ------------------------------------------------------------------
// 视觉类效果：后端只维护开关与倒计时，画面由前端根据 active 渲染。
// 这种设计的好处是"停"只需要改一个 bool，前端下一轮轮询立刻恢复。
// ------------------------------------------------------------------

// armVisual 启动一个限时视觉效果的通用逻辑。
func (e *Engine) armVisual(name string, seconds int, detail string) {
	seconds = clamp(seconds, 1, maxVisualSec)

	e.mu.Lock()
	e.gen[name]++
	myGen := e.gen[name]
	e.active[name] = true
	e.params[name] = fmt.Sprintf("%ds · %s", seconds, detail)
	e.logLocked("[%s] 启动：%s（%ds 后自动恢复）", strings.ToUpper(name), detail, seconds)
	e.mu.Unlock()

	// 到点自动恢复。用"代数"校验：如果期间用户又触发了新的一次，
	// 旧定时器的代号对不上，就不会误停新效果。
	time.AfterFunc(time.Duration(seconds)*time.Second, func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.gen[name] == myGen && e.active[name] {
			e.active[name] = false
			delete(e.params, name)
			e.logLocked("[%s] 计时结束，已自动恢复", strings.ToUpper(name))
		}
	})
}

// BSOD 触发模拟蓝屏。code 是伪造的 STOP 错误码。
func (e *Engine) BSOD(seconds int, code string) {
	if code == "" {
		code = "0x0000007B"
	}
	e.armVisual("bsod", seconds, "STOP: "+code)
}

// Glitch 触发屏幕故障视觉特效。
func (e *Engine) Glitch(seconds int) {
	e.armVisual("glitch", seconds, "屏幕信号故障")
}

// Gibberish 触发全屏乱码洪流。
func (e *Engine) Gibberish(seconds int) {
	e.armVisual("gibberish", seconds, "乱码数据流")
}

// Popup 触发温和的弹窗群（前端 DOM 弹窗，不是系统级窗口）。
func (e *Engine) Popup(count int) {
	count = clamp(count, 1, 10)
	e.armVisual("popup", 12, fmt.Sprintf("%d 个弹窗", count))
}

// FakeErr 触发一个逼真的假系统错误对话框。
func (e *Engine) FakeErr(code string) {
	if code == "" {
		code = "0x80070005"
	}
	e.armVisual("fakeerr", 12, "错误 "+code)
}

// ------------------------------------------------------------------
// CPU 烤机：启动 N 个 goroutine 做真计算，但有严格的时间/线程上限。
// ------------------------------------------------------------------

// Bake 启动限时 CPU 压力测试。
func (e *Engine) Bake(seconds, workers int) {
	seconds = clamp(seconds, 1, maxBakeSeconds)
	workers = clamp(workers, 1, maxBakeWorkers)

	e.mu.Lock()
	// 如果上一轮烤机还在跑，先收掉它。
	if e.stopBake != nil {
		close(e.stopBake)
		e.stopBake = nil
	}
	stop := make(chan struct{})
	e.stopBake = stop
	e.gen["bake"]++
	myGen := e.gen["bake"]
	e.active["bake"] = true
	e.params["bake"] = fmt.Sprintf("%d 线程 / %d 秒", workers, seconds)
	e.logLocked("[BAKE] 启动烤机：%d 线程，%d 秒（硬上限 %d 秒）", workers, seconds, maxBakeSeconds)
	e.mu.Unlock()

	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	var wg sync.WaitGroup

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(seed uint64) {
			defer wg.Done()
			x := seed | 1
			rounds := 0
			for {
				// 双重退出条件：通道关闭（手动停）或到达截止时间。
				select {
				case <-stop:
					return
				default:
				}
				if time.Now().After(deadline) {
					return
				}

				// xorshift64* —— 计算密集但很简单，编译器无法优化掉。
				// atomic.AddUint64 保证结果被真正写回内存。
				x ^= x >> 12
				x ^= x << 25
				x ^= x >> 27
				atomic.AddUint64(&e.burn, x*2685821657736338717)

				// 每 8192 轮让出一次，避免把 HTTP 服务完全饿死。
				rounds++
				if rounds&8191 == 0 {
					runtime.Gosched()
				}
			}
		}(uint64(i) + 1)
	}

	// 兜底定时器：即使 goroutine 因为某种原因没自查到 deadline，也会被叫停。
	time.AfterFunc(time.Duration(seconds)*time.Second, func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.gen["bake"] == myGen && e.active["bake"] {
			e.stopLockedReason("bake", true)
		}
	})

	// worker 自然结束后清理状态，让前端状态同步。
	go func() {
		wg.Wait()
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.gen["bake"] == myGen && e.active["bake"] {
			e.active["bake"] = false
			delete(e.params, "bake")
			if e.stopBake != nil {
				close(e.stopBake)
				e.stopBake = nil
			}
			e.gen["bake"]++
			e.logLocked("[BAKE] 计时结束，已自动停止")
		}
	}()
}

// ------------------------------------------------------------------
// 内存气球：限时、限量的内存分配，到点或紧急制动时释放。
// ------------------------------------------------------------------

// Balloon 分配一块内存并逐页触碰，制造真实的内存占用。
func (e *Engine) Balloon(mb, seconds int) {
	mb = clamp(mb, 16, maxBalloonMB)
	seconds = clamp(seconds, 1, maxBalloonSec)

	// 在锁外做分配，避免持锁期间allocate大块内存阻塞其他请求。
	mem := make([]byte, mb*1024*1024)
	for i := 0; i < len(mem); i += 4096 {
		mem[i] = 1 // 触碰每一页，确保真正落到物理内存
	}

	e.mu.Lock()
	if e.active["balloon"] {
		e.stopLocked("balloon")
	}
	e.balloonMem = mem
	e.gen["balloon"]++
	myGen := e.gen["balloon"]
	e.active["balloon"] = true
	e.params["balloon"] = fmt.Sprintf("%d MB / %d 秒", mb, seconds)
	e.logLocked("[BALLOON] 已占用 %d MB（%d 秒后自动释放）", mb, seconds)
	e.mu.Unlock()

	time.AfterFunc(time.Duration(seconds)*time.Second, func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.gen["balloon"] == myGen && e.active["balloon"] {
			e.stopLockedReason("balloon", true)
		}
	})
}

// ------------------------------------------------------------------
// 混沌模式：在限定时间内随机穿插上述无害效果。
// ------------------------------------------------------------------

// Chaos 启动随机混沌调度。
func (e *Engine) Chaos(seconds int) {
	seconds = clamp(seconds, 5, maxChaosSec)

	e.mu.Lock()
	if e.active["chaos"] {
		e.stopLocked("chaos")
	}
	stop := make(chan struct{})
	e.stopChaos = stop
	e.gen["chaos"]++
	myGen := e.gen["chaos"]
	e.active["chaos"] = true
	e.params["chaos"] = fmt.Sprintf("%d 秒随机混沌", seconds)
	e.logLocked("[CHAOS] 混沌模式启动：%d 秒", seconds)
	e.mu.Unlock()

	go func() {
		effects := []string{"bsod", "glitch", "gibberish", "popup", "fakeerr"}
		r := rand.New(rand.NewSource(time.Now().UnixNano()))
		deadline := time.Now().Add(time.Duration(seconds) * time.Second)

		for {
			select {
			case <-stop:
				return
			default:
			}
			if time.Now().After(deadline) {
				break
			}

			switch effects[r.Intn(len(effects))] {
			case "bsod":
				e.BSOD(3, "0x0000007B")
			case "glitch":
				e.Glitch(4)
			case "gibberish":
				e.Gibberish(4)
			case "popup":
				e.Popup(3)
			case "fakeerr":
				e.FakeErr("0x80070005")
			}

			wait := time.Duration(1+r.Intn(3)) * time.Second
			select {
			case <-stop:
				return
			case <-time.After(wait):
			}
		}

		e.mu.Lock()
		defer e.mu.Unlock()
		if e.gen["chaos"] == myGen && e.active["chaos"] {
			e.stopLockedReason("chaos", true)
		}
	}()
}

// ------------------------------------------------------------------
// 停止与紧急制动
// ------------------------------------------------------------------

// Stop 停止单个效果。
func (e *Engine) Stop(name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.stopLocked(name)
}

// stopLocked 停止单个效果的具体实现。调用者必须已持有 mu。
func (e *Engine) stopLocked(name string) {
	e.stopLockedReason(name, false)
}

// stopLockedReason 是带停止原因的版本。
// auto=true 表示"计时到点自动恢复"，false 表示"用户手动停止"。
// 区分这两者很重要：运维日志里把自动恢复写成"手动停止"会误导排障。
func (e *Engine) stopLockedReason(name string, auto bool) {
	if !e.active[name] {
		return // 幂等：已经停了就直接返回，避免重复 close channel
	}
	e.active[name] = false
	delete(e.params, name)
	e.gen[name]++ // 让所有旧定时器失效

	switch name {
	case "bake":
		if e.stopBake != nil {
			close(e.stopBake)
			e.stopBake = nil
		}
		if auto {
			e.logLocked("[BAKE] 计时结束，已自动停止")
		} else {
			e.logLocked("[BAKE] 已手动停止")
		}
	case "balloon":
		e.balloonMem = nil
		runtime.GC()
		if auto {
			e.logLocked("[BALLOON] 计时结束，内存已自动释放")
		} else {
			e.logLocked("[BALLOON] 内存已手动释放")
		}
	case "chaos":
		if e.stopChaos != nil {
			close(e.stopChaos)
			e.stopChaos = nil
		}
		if auto {
			e.logLocked("[CHAOS] 计时结束，混沌已平息")
		} else {
			e.logLocked("[CHAOS] 已手动停止")
		}
	default:
		if auto {
			e.logLocked("[%s] 计时结束，已自动恢复", strings.ToUpper(name))
		} else {
			e.logLocked("[%s] 已手动恢复", strings.ToUpper(name))
		}
	}
}

// Panic 是紧急制动：一口气停掉所有正在运行的效果。
// 这是整个项目最重要的安全出口，托盘菜单、全局热键、控制台按钮都指向它。
func (e *Engine) Panic() {
	e.mu.Lock()
	names := make([]string, 0, len(e.active))
	for name, on := range e.active {
		if on {
			names = append(names, name)
		}
	}
	sort.Strings(names) // 固定顺序，日志更可读
	for _, name := range names {
		e.stopLocked(name)
	}
	e.logLocked("!!! 紧急制动：已停止全部 %d 项效果 !!!", len(names))
	e.mu.Unlock()

	// PATHOGEN 必须单独清：它有平台资源（托盘图标/覆盖层）要回收。
	// 注意不能持着 e.mu 调它，否则它写日志时会再次拿 e.mu 造成死锁。
	if e.pathogen != nil {
		e.pathogen.ClearAll()
	}
}

// SysInfo 返回运行时的系统/进程信息，供控制面板的"体检"面板使用。
func (e *Engine) SysInfo() map[string]interface{} {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return map[string]interface{}{
		"go_version":    runtime.Version(),
		"num_cpu":       runtime.NumCPU(),
		"num_goroutine": runtime.NumGoroutine(),
		"heap_mb":       m.HeapAlloc / 1024 / 1024,
		"sys_mb":        m.Sys / 1024 / 1024,
		"burn":          atomic.LoadUint64(&e.burn),
	}
}
