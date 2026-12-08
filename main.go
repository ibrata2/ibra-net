package main

import (
	"embed"
	"encoding/json"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

//go:embed web
var webFS embed.FS

func main() {
	cfg := loadConfig()
	for _, a := range os.Args[1:] {
		switch a {
		case "--restore", "/restore":
			setSystemProxy(false)
			cfg.Boost = false
			cfg.save()
			if len(os.Args) > 2 && os.Args[2] == "--quiet" {
				return
			}
			msgBox("تم إرجاع إعدادات الإنترنت إلى الوضع الطبيعي.")
			return
		}
	}

	// single instance: if already running just show its window
	if c, err := net.DialTimeout("tcp", uiAddr, 600*time.Millisecond); err == nil {
		c.Close()
		openUI("http://" + uiAddr + "/")
		return
	}

	// safety: a stale proxy from a crash would leave the PC without internet
	if !cfg.Boost && systemProxyIsOurs() {
		setSystemProxy(false)
	}

	mgr = newManager(cfg)
	go mgr.loop()
	go dls.tick()

	if err := startProxy(proxyAddr); err != nil {
		setSystemProxy(false)
		msgBox("المنفذ 8899 مشغول ببرنامج ثاني. سد البرنامج الثاني وشغل IBRA NET من جديد.")
		return
	}
	if cfg.Boost {
		setSystemProxy(true)
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() { <-sig; shutdown() }()

	ln, err := net.Listen("tcp", uiAddr)
	if err != nil {
		msgBox("تعذر تشغيل الواجهة: " + err.Error())
		return
	}
	if len(os.Args) < 2 || os.Args[1] != "--background" {
		go func() { time.Sleep(300 * time.Millisecond); openUI("http://" + uiAddr + "/") }()
	}
	http.Serve(ln, routes())
}

func shutdown() {
	if mgr != nil && mgr.cfg.Boost {
		setSystemProxy(false)
	}
	os.Exit(0)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(v)
}

func routes() http.Handler {
	mux := http.NewServeMux()
	sub, _ := fs.Sub(webFS, "web")
	mux.Handle("/", http.FileServer(http.FS(sub)))

	mux.HandleFunc("/api/state", func(w http.ResponseWriter, r *http.Request) {
		mgr.mu.RLock()
		ls := []map[string]any{}
		var rx, tx float64
		var active int64
		alive := 0
		for _, l := range mgr.lines {
			a := atomic.LoadInt64(&l.active)
			ls = append(ls, map[string]any{"id": l.ID, "name": l.Name, "enabled": l.Enabled, "alive": l.Alive,
				"ping": l.PingMs, "speedTest": l.SpeedMbs, "rx": l.rxRate, "tx": l.txRate, "active": a,
				"rxTotal": atomic.LoadInt64(&l.rxTotal), "errors": atomic.LoadInt64(&l.Errors)})
			if l.Enabled && l.Alive {
				rx += l.rxRate
				tx += l.txRate
				active += a
				alive++
			}
		}
		mgr.mu.RUnlock()
		sort.Slice(ls, func(i, j int) bool { return ls[i]["name"].(string) < ls[j]["name"].(string) })
		speedTest.mu.Lock()
		st := map[string]any{"running": speedTest.Running, "results": speedTest.Results, "total": speedTest.Total, "phase": speedTest.Phase}
		speedTest.mu.Unlock()
		cfg := mgr.cfg
		writeJSON(w, map[string]any{"lines": ls, "rx": rx, "tx": tx, "active": active, "alive": alive,
			"boost": cfg.Boost, "mode": cfg.Mode, "segments": cfg.Segments, "downloadDir": cfg.DownloadDir,
			"sticky": cfg.StickySites, "lang": cfg.Lang, "version": appVer, "proxy": proxyAddr,
			"speedTest": st, "downloads": dls.snapshot()})
	})

	mux.HandleFunc("/api/boost", func(w http.ResponseWriter, r *http.Request) {
		on := r.URL.Query().Get("on") == "1"
		mgr.cfg.Boost = on
		mgr.cfg.save()
		setSystemProxy(on)
		writeJSON(w, map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/line", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		on := r.URL.Query().Get("on") == "1"
		mgr.mu.Lock()
		if l, ok := mgr.lines[id]; ok {
			l.Enabled = on
			out := []string{}
			for _, d := range mgr.cfg.Disabled {
				if d != l.Name && d != l.ID {
					out = append(out, d)
				}
			}
			if !on {
				out = append(out, l.Name)
			}
			mgr.cfg.Disabled = out
		}
		mgr.mu.Unlock()
		mgr.cfg.save()
		writeJSON(w, map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/settings", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Mode     *string   `json:"mode"`
			Segments *int      `json:"segments"`
			Sticky   *[]string `json:"sticky"`
			Dir      *string   `json:"downloadDir"`
			Lang     *string   `json:"lang"`
		}
		json.NewDecoder(r.Body).Decode(&in)
		c := mgr.cfg
		if in.Mode != nil && (*in.Mode == "smart" || *in.Mode == "round") {
			c.Mode = *in.Mode
		}
		if in.Segments != nil && *in.Segments >= 1 && *in.Segments <= 16 {
			c.Segments = *in.Segments
		}
		if in.Sticky != nil {
			out := []string{}
			for _, s := range *in.Sticky {
				s = strings.ToLower(strings.TrimSpace(s))
				s = strings.TrimPrefix(strings.TrimPrefix(s, "https://"), "http://")
				s = strings.TrimPrefix(strings.Split(s, "/")[0], "www.")
				if s != "" {
					out = append(out, s)
				}
			}
			c.StickySites = out
		}
		if in.Dir != nil && strings.TrimSpace(*in.Dir) != "" {
			c.DownloadDir = strings.TrimSpace(*in.Dir)
		}
		if in.Lang != nil {
			c.Lang = *in.Lang
		}
		c.save()
		writeJSON(w, map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/rescan", func(w http.ResponseWriter, r *http.Request) {
		mgr.scan()
		mgr.health()
		writeJSON(w, map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/speedtest", func(w http.ResponseWriter, r *http.Request) {
		go speedTest.run()
		writeJSON(w, map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/download", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			URL string `json:"url"`
		}
		json.NewDecoder(r.Body).Decode(&in)
		d, err := dls.start(in.URL)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "id": d.ID})
	})

	mux.HandleFunc("/api/dl-action", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
		switch r.URL.Query().Get("do") {
		case "cancel":
			dls.cancel(id)
		case "remove":
			dls.remove(id)
		case "open":
			if d := dls.find(id); d != nil {
				openPath(d.Path, false)
			}
		case "folder":
			if d := dls.find(id); d != nil {
				openPath(d.Path, true)
			}
		case "retry":
			if d := dls.find(id); d != nil {
				dls.remove(id)
				dls.start(d.URL)
			}
		}
		writeJSON(w, map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/open-dir", func(w http.ResponseWriter, r *http.Request) {
		os.MkdirAll(mgr.cfg.DownloadDir, 0755)
		openPath(mgr.cfg.DownloadDir, false)
		writeJSON(w, map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/open-url", func(w http.ResponseWriter, r *http.Request) {
		u := r.URL.Query().Get("u")
		if strings.HasPrefix(u, "https://") {
			openPath(u, false)
		}
		writeJSON(w, map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/quit", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"ok": true})
		go func() { time.Sleep(300 * time.Millisecond); shutdown() }()
	})

	// only accept requests from this PC's own UI
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// custom header = other websites can't call these (browser blocks it without a preflight we never allow)
		if strings.HasPrefix(r.URL.Path, "/api/") && r.Header.Get("X-IBRA") != "1" {
			http.Error(w, "forbidden", 403)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			if h := r.Host; h != uiAddr && h != "localhost:8898" {
				http.Error(w, "forbidden", 403)
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}
