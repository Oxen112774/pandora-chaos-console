package main

// server.go —— 内置 HTTP 控制面板
//
// 只监听 127.0.0.1，不对外网卡开放，不写 Cookie，不做任何外传。
// 前端页面用 go:embed 编译进二进制，所以分发时只有一个 exe，没有附带文件。

import (
	"embed"
	"encoding/json"
	"net"
	"net/http"
	"strconv"
)

//go:embed web/index.html
var webFS embed.FS

type Server struct {
	engine *Engine
}

func NewServer(e *Engine) *Server {
	return &Server{engine: e}
}

// Start 在已绑定的 listener 上提供服务。
func (s *Server) Start(ln net.Listener) error {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/api/status", s.handleStatus)
	mux.HandleFunc("/api/sysinfo", s.handleSysInfo)
	mux.HandleFunc("/api/trigger", s.handleTrigger)
	mux.HandleFunc("/api/stop", s.handleStop)
	mux.HandleFunc("/api/panic", s.handlePanic)
	mux.HandleFunc("/api/pathogen/status", s.handlePathogenStatus)
	mux.HandleFunc("/api/pathogen/config", s.handlePathogenConfig)
	mux.HandleFunc("/api/pathogen/trigger", s.handlePathogenTrigger)
	mux.HandleFunc("/api/pathogen/stop", s.handlePathogenStop)
	mux.HandleFunc("/api/pathogen/clear", s.handlePathogenClear)
	return http.Serve(ln, mux)
}

// ---------------- 工具函数 ----------------

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

func requirePost(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost {
		http.Error(w, "405 method not allowed", http.StatusMethodNotAllowed)
		return false
	}
	return true
}

func atoiDefault(s string, def int) int {
	if s == "" {
		return def
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return v
}

// ---------------- 路由 ----------------

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	data, err := webFS.ReadFile("web/index.html")
	if err != nil {
		http.Error(w, "page not embedded", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.engine.Status())
}

func (s *Server) handleSysInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.engine.SysInfo())
}

// handleTrigger 是统一的触发入口： /api/trigger?effect=bsod&seconds=8
func (s *Server) handleTrigger(w http.ResponseWriter, r *http.Request) {
	if !requirePost(w, r) {
		return
	}

	q := r.URL.Query()
	effect := q.Get("effect")
	seconds := atoiDefault(q.Get("seconds"), 8)

	switch effect {
	case "bsod":
		s.engine.BSOD(seconds, q.Get("code"))
	case "bake":
		s.engine.Bake(seconds, atoiDefault(q.Get("workers"), 4))
	case "balloon":
		s.engine.Balloon(atoiDefault(q.Get("mb"), 128), seconds)
	case "glitch":
		s.engine.Glitch(seconds)
	case "gibberish":
		s.engine.Gibberish(seconds)
	case "popup":
		s.engine.Popup(atoiDefault(q.Get("count"), 4))
	case "fakeerr":
		s.engine.FakeErr(q.Get("code"))
	case "chaos":
		s.engine.Chaos(seconds)
	default:
		http.Error(w, "unknown effect: "+effect, http.StatusBadRequest)
		return
	}

	writeJSON(w, map[string]interface{}{
		"ok":     true,
		"effect": effect,
		"status": s.engine.Status(),
	})
}

// handleStop 停止单个效果。前端蓝屏上的"恢复"按钮走这里。
func (s *Server) handleStop(w http.ResponseWriter, r *http.Request) {
	if !requirePost(w, r) {
		return
	}
	name := r.URL.Query().Get("effect")
	s.engine.Stop(name)
	writeJSON(w, map[string]interface{}{
		"ok":      true,
		"stopped": name,
		"status":  s.engine.Status(),
	})
}

// handlePanic 是全局紧急制动。
func (s *Server) handlePanic(w http.ResponseWriter, r *http.Request) {
	if !requirePost(w, r) {
		return
	}
	s.engine.Panic()
	writeJSON(w, map[string]interface{}{
		"ok":     true,
		"status": s.engine.Status(),
	})
}

// ---------------- PATHOGEN 伪感染套件 ----------------

func (s *Server) handlePathogenStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.engine.PathogenStatus())
}

func (s *Server) handlePathogenConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		writeJSON(w, s.engine.PathogenStatus().Config)
		return
	}
	if !requirePost(w, r) {
		return
	}
	c := s.engine.PathogenStatus().Config
	q := r.URL.Query()
	if v := q.Get("max_tray_icons"); v != "" {
		c.MaxTrayIcons = atoiDefault(v, c.MaxTrayIcons)
	}
	if v := q.Get("max_duration"); v != "" {
		c.MaxDuration = atoiDefault(v, c.MaxDuration)
	}
	if v := q.Get("cooldown_sec"); v != "" {
		c.CooldownSec = atoiDefault(v, c.CooldownSec)
	}
	if v := q.Get("allow_desktop"); v != "" {
		c.AllowDesktop = v == "1" || v == "true"
	}
	if v := q.Get("auto_degrade"); v != "" {
		c.AutoDegrade = v == "1" || v == "true"
	}
	if v := q.Get("degrade_mem_mb"); v != "" {
		c.DegradeMemMB = uint64(atoiDefault(v, int(c.DegradeMemMB)))
	}
	s.engine.PathogenSetConfig(c)
	writeJSON(w, map[string]interface{}{
		"ok":     true,
		"config": s.engine.PathogenStatus().Config,
	})
}

func (s *Server) handlePathogenTrigger(w http.ResponseWriter, r *http.Request) {
	if !requirePost(w, r) {
		return
	}
	q := r.URL.Query()
	name := q.Get("effect")
	seconds := atoiDefault(q.Get("seconds"), 10)
	count := atoiDefault(q.Get("count"), 12)
	blocked, reason := s.engine.PathogenTrigger(name, seconds, count)
	writeJSON(w, map[string]interface{}{
		"ok":      !blocked,
		"blocked": blocked,
		"reason":  reason,
		"status":  s.engine.PathogenStatus(),
	})
}

func (s *Server) handlePathogenStop(w http.ResponseWriter, r *http.Request) {
	if !requirePost(w, r) {
		return
	}
	s.engine.PathogenStop(r.URL.Query().Get("effect"))
	writeJSON(w, map[string]interface{}{
		"ok":     true,
		"status": s.engine.PathogenStatus(),
	})
}

func (s *Server) handlePathogenClear(w http.ResponseWriter, r *http.Request) {
	if !requirePost(w, r) {
		return
	}
	s.engine.PathogenClearAll()
	writeJSON(w, map[string]interface{}{
		"ok":     true,
		"status": s.engine.PathogenStatus(),
	})
}
