package main

import (
	"context"
	"errors"
	"hash/fnv"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Line = one internet source (one network adapter with its own IPv4).
type Line struct {
	ID       string // the local IPv4, used as key
	Name     string // adapter name, e.g. "Wi-Fi 2"
	IP       net.IP
	Enabled  bool
	Alive    bool
	PingMs   int64
	SpeedMbs float64 // last speed-test result in Mbit/s (0 = not tested)
	Errors   int64

	active   int64 // open connections
	rxTotal  int64
	txTotal  int64
	rxRate   float64 // bytes/s
	txRate   float64
	lastRx   int64
	lastTx   int64
	failedAt time.Time
}

type Manager struct {
	mu       sync.RWMutex
	lines    map[string]*Line
	cfg      *Config
	rr       uint64
	ignoreRe []string
}

var mgr *Manager

func newManager(cfg *Config) *Manager {
	m := &Manager{lines: map[string]*Line{}, cfg: cfg,
		ignoreRe: []string{"loopback", "vmware", "virtualbox", "vbox", "hyper-v", "vethernet", "wsl", "docker", "tap-", "tun", "wireguard", "ibra vpn", "npcap", "zerotier", "tailscale", "radmin", "hamachi"}}
	return m
}

// scan finds network adapters that have a usable IPv4 address.
func (m *Manager) scan() {
	if t := os.Getenv("IBRA_TEST_LINES"); t != "" { // developer test hook
		for i, ip := range strings.Split(t, ",") {
			m.mu.Lock()
			if _, ok := m.lines[ip]; !ok {
				m.lines[ip] = &Line{ID: ip, IP: net.ParseIP(ip).To4(), Name: "Test " + strconv.Itoa(i+1), Enabled: true}
			}
			m.mu.Unlock()
		}
		return
	}
	ifs, err := net.Interfaces()
	if err != nil {
		return
	}
	seen := map[string]bool{}
	for _, it := range ifs {
		if it.Flags&net.FlagUp == 0 || it.Flags&net.FlagLoopback != 0 {
			continue
		}
		lname := strings.ToLower(it.Name)
		skip := false
		for _, s := range m.ignoreRe {
			if strings.Contains(lname, s) {
				skip = true
				break
			}
		}
		if skip {
			continue
		}
		addrs, _ := it.Addrs()
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipn.IP.To4()
			if ip4 == nil || ip4.IsLinkLocalUnicast() || ip4.IsLoopback() {
				continue
			}
			id := ip4.String()
			seen[id] = true
			m.mu.Lock()
			l, ok := m.lines[id]
			if !ok {
				l = &Line{ID: id, IP: ip4, Enabled: !m.cfg.isDisabled(id, it.Name)}
				m.lines[id] = l
			}
			l.Name = it.Name
			m.mu.Unlock()
			break // one IPv4 per adapter is enough
		}
	}
	m.mu.Lock()
	for id := range m.lines {
		if !seen[id] {
			delete(m.lines, id)
		}
	}
	m.mu.Unlock()
}

// health checks every line by opening a real TCP connection through it.
func (m *Manager) health() {
	m.mu.RLock()
	ls := make([]*Line, 0, len(m.lines))
	for _, l := range m.lines {
		ls = append(ls, l)
	}
	m.mu.RUnlock()
	var wg sync.WaitGroup
	for _, l := range ls {
		wg.Add(1)
		go func(l *Line) {
			defer wg.Done()
			best := int64(-1)
			targets := []string{"1.1.1.1:443", "8.8.8.8:443", "9.9.9.9:443"}
			if t := os.Getenv("IBRA_TEST_HEALTH"); t != "" {
				targets = []string{t}
			}
			for _, target := range targets {
				d := net.Dialer{Timeout: 3 * time.Second, LocalAddr: &net.TCPAddr{IP: l.IP}}
				t0 := time.Now()
				c, err := d.Dial("tcp4", target)
				if err == nil {
					c.Close()
					best = time.Since(t0).Milliseconds()
					break
				}
			}
			m.mu.Lock()
			l.Alive = best >= 0
			if best >= 0 {
				l.PingMs = best
			}
			m.mu.Unlock()
		}(l)
	}
	wg.Wait()
}

func (m *Manager) usable() []*Line {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []*Line{}
	for _, l := range m.lines {
		if l.Enabled && l.Alive && time.Since(l.failedAt) > 8*time.Second {
			out = append(out, l)
		}
	}
	if len(out) == 0 { // fall back to anything enabled+alive even if recently failed
		for _, l := range m.lines {
			if l.Enabled && l.Alive {
				out = append(out, l)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func weight(l *Line) float64 {
	if l.SpeedMbs > 0.5 {
		return l.SpeedMbs
	}
	return 10 // untested lines get an equal default share
}

// pick chooses the line for a new connection.
// Sticky hosts (social / banking) always use the same line so the site sees one IP.
func (m *Manager) pick(host string, exclude map[string]bool) *Line {
	ls := m.usable()
	cands := ls[:0:0]
	for _, l := range ls {
		if !exclude[l.ID] {
			cands = append(cands, l)
		}
	}
	if len(cands) == 0 {
		return nil
	}
	if host != "" && m.cfg.isSticky(host) {
		h := fnv.New32a()
		h.Write([]byte(baseDomain(host)))
		return cands[int(h.Sum32())%len(cands)]
	}
	if m.cfg.Mode == "round" {
		n := atomic.AddUint64(&m.rr, 1)
		return cands[int(n)%len(cands)]
	}
	// "smart": least loaded relative to speed
	var best *Line
	bestScore := 1e18
	start := int(atomic.AddUint64(&m.rr, 1)) // rotate the starting point so ties are shared fairly
	for k := range cands {
		l := cands[(start+k)%len(cands)]
		s := (float64(atomic.LoadInt64(&l.active)) + 1) / weight(l)
		if s < bestScore {
			bestScore, best = s, l
		}
	}
	return best
}

func baseDomain(h string) string {
	h = strings.ToLower(strings.TrimSuffix(h, "."))
	p := strings.Split(h, ".")
	if len(p) <= 2 {
		return h
	}
	return strings.Join(p[len(p)-2:], ".")
}

var errNoLine = errors.New("لا يوجد خط إنترنت شغال")

// dialVia opens a TCP connection to host:port leaving from the given line.
func dialVia(ctx context.Context, l *Line, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips := []net.IP{}
	if ip := net.ParseIP(host); ip != nil {
		if ip.To4() == nil {
			return nil, errors.New("ipv6 target")
		}
		ips = append(ips, ip)
	} else {
		r := lineResolver(l)
		found, err := r.LookupIP(ctx, "ip4", host)
		if err != nil || len(found) == 0 {
			found, err = net.DefaultResolver.LookupIP(ctx, "ip4", host)
			if err != nil {
				return nil, err
			}
		}
		ips = found
	}
	d := net.Dialer{Timeout: 10 * time.Second, LocalAddr: &net.TCPAddr{IP: l.IP}, KeepAlive: 30 * time.Second}
	var last error
	for i, ip := range ips {
		if i >= 3 {
			break
		}
		c, err := d.DialContext(ctx, "tcp4", net.JoinHostPort(ip.String(), port))
		if err == nil {
			atomic.AddInt64(&l.active, 1)
			return &countConn{Conn: c, l: l}, nil
		}
		last = err
	}
	return nil, last
}

// lineResolver asks public DNS through the same line, so each line resolves with its own route.
func lineResolver(l *Line) *net.Resolver {
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
		d := net.Dialer{Timeout: 3 * time.Second, LocalAddr: &net.UDPAddr{IP: l.IP}}
		return d.DialContext(ctx, "udp4", "1.1.1.1:53")
	}}
}

// dialSmart picks a line and falls back to the others on failure.
func (m *Manager) dialSmart(ctx context.Context, addr string) (net.Conn, error) {
	host, _, _ := net.SplitHostPort(addr)
	tried := map[string]bool{}
	var last error = errNoLine
	for i := 0; i < 4; i++ {
		l := m.pick(host, tried)
		if l == nil {
			break
		}
		tried[l.ID] = true
		c, err := dialVia(ctx, l, addr)
		if err == nil {
			return c, nil
		}
		last = err
		atomic.AddInt64(&l.Errors, 1)
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			m.mu.Lock()
			l.failedAt = time.Now()
			m.mu.Unlock()
		}
	}
	return nil, last
}

// countConn counts bytes per line and tracks open connections.
type countConn struct {
	net.Conn
	l      *Line
	closed int32
}

func (c *countConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	atomic.AddInt64(&c.l.rxTotal, int64(n))
	return n, err
}
func (c *countConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	atomic.AddInt64(&c.l.txTotal, int64(n))
	return n, err
}
func (c *countConn) Close() error {
	if atomic.CompareAndSwapInt32(&c.closed, 0, 1) {
		atomic.AddInt64(&c.l.active, -1)
	}
	return c.Conn.Close()
}

// rates updates per-second speeds.
func (m *Manager) rates() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, l := range m.lines {
		rx := atomic.LoadInt64(&l.rxTotal)
		tx := atomic.LoadInt64(&l.txTotal)
		l.rxRate = l.rxRate*0.4 + float64(rx-l.lastRx)*0.6
		l.txRate = l.txRate*0.4 + float64(tx-l.lastTx)*0.6
		l.lastRx, l.lastTx = rx, tx
	}
}

func (m *Manager) loop() {
	m.scan()
	m.health()
	tick := time.NewTicker(time.Second)
	n := 0
	for range tick.C {
		n++
		m.rates()
		if n%10 == 0 {
			m.scan()
		}
		if n%15 == 0 {
			go m.health()
		}
	}
}
