package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Multi-line downloader: one file is cut into chunks and every line downloads chunks at the same time,
// so a single file gets the SUM of all lines' speeds.

const chunkSize = 4 << 20 // 4 MB

type Download struct {
	ID       int64            `json:"id"`
	URL      string           `json:"url"`
	Name     string           `json:"name"`
	Path     string           `json:"path"`
	Size     int64            `json:"size"`
	Done     int64            `json:"done"`
	Speed    float64          `json:"speed"`
	Status   string           `json:"status"` // starting | running | paused | done | error | canceled
	Error    string           `json:"error"`
	Parts    bool             `json:"parts"` // server supports splitting
	PerLine  map[string]int64 `json:"perLine"`
	Started  int64            `json:"started"`
	Finished int64            `json:"finished"`

	mu       sync.Mutex
	cancel   context.CancelFunc
	lastDone int64
}

type DLManager struct {
	mu   sync.Mutex
	list []*Download
	seq  int64
}

var dls = &DLManager{}

var badName = regexp.MustCompile(`[<>:"/\\|?*\x00-\x1f]`)

func cleanName(n string) string {
	n = badName.ReplaceAllString(n, "_")
	n = strings.Trim(n, " .")
	if n == "" {
		n = "download"
	}
	if len(n) > 180 {
		ext := filepath.Ext(n)
		n = n[:180-len(ext)] + ext
	}
	return n
}

func uniquePath(dir, name string) string {
	p := filepath.Join(dir, name)
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	for i := 1; ; i++ {
		if _, err := os.Stat(p); os.IsNotExist(err) {
			if _, err2 := os.Stat(p + ".ibrapart"); os.IsNotExist(err2) {
				return p
			}
		}
		p = filepath.Join(dir, fmt.Sprintf("%s (%d)%s", base, i, ext))
	}
}

func clientFor(l *Line) *http.Client {
	return &http.Client{Transport: transportFor(l), Timeout: 0}
}

func (dm *DLManager) start(raw string) (*Download, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, errors.New("الرابط غير صحيح")
	}
	d := &Download{URL: u.String(), Status: "starting", PerLine: map[string]int64{}, Started: time.Now().Unix()}
	dm.mu.Lock()
	dm.seq++
	d.ID = dm.seq
	dm.list = append([]*Download{d}, dm.list...)
	dm.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	d.cancel = cancel
	go d.run(ctx)
	return d, nil
}

func (d *Download) fail(err error) {
	d.mu.Lock()
	if d.Status != "canceled" {
		d.Status = "error"
		d.Error = err.Error()
	}
	d.mu.Unlock()
}

func (d *Download) run(ctx context.Context) {
	lines := mgr.usable()
	if len(lines) == 0 {
		d.fail(errNoLine)
		return
	}
	// probe: ask for byte 0 to learn size, name and whether splitting works
	var resp *http.Response
	var err error
	for _, l := range lines {
		req, _ := http.NewRequestWithContext(ctx, "GET", d.URL, nil)
		req.Header.Set("Range", "bytes=0-0")
		req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36")
		resp, err = clientFor(l).Do(req)
		if err == nil {
			break
		}
	}
	if err != nil {
		d.fail(err)
		return
	}
	finalURL := resp.Request.URL.String()
	name := ""
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		if _, p, e := mime.ParseMediaType(cd); e == nil {
			name = p["filename"]
		}
	}
	if name == "" {
		name, _ = url.PathUnescape(path.Base(resp.Request.URL.Path))
		if name == "/" || name == "." {
			name = resp.Request.URL.Host
		}
		if filepath.Ext(name) == "" {
			if exts, _ := mime.ExtensionsByType(resp.Header.Get("Content-Type")); len(exts) > 0 {
				name += exts[0]
			}
		}
	}
	var size int64 = -1
	parts := false
	if resp.StatusCode == http.StatusPartialContent {
		var a, b, total int64
		if _, e := fmt.Sscanf(resp.Header.Get("Content-Range"), "bytes %d-%d/%d", &a, &b, &total); e == nil && total > 0 {
			size, parts = total, true
		}
	} else if resp.StatusCode == 200 {
		size = resp.ContentLength
	} else {
		resp.Body.Close()
		d.fail(fmt.Errorf("السيرفر رد: %s", resp.Status))
		return
	}
	resp.Body.Close()

	os.MkdirAll(mgr.cfg.DownloadDir, 0755)
	d.mu.Lock()
	d.Name = cleanName(name)
	d.Path = uniquePath(mgr.cfg.DownloadDir, d.Name)
	d.Name = filepath.Base(d.Path)
	d.Size, d.Parts, d.Status = size, parts, "running"
	d.mu.Unlock()

	tmp := d.Path + ".ibrapart"
	f, err := os.Create(tmp)
	if err != nil {
		d.fail(err)
		return
	}
	if parts {
		f.Truncate(size)
		err = d.multi(ctx, f, finalURL, size)
	} else {
		err = d.single(ctx, f, finalURL, lines[0])
	}
	f.Close()
	if err != nil {
		os.Remove(tmp)
		d.fail(err)
		return
	}
	os.Rename(tmp, d.Path)
	d.mu.Lock()
	d.Status = "done"
	d.Finished = time.Now().Unix()
	d.mu.Unlock()
}

func (d *Download) add(lineID string, n int64) {
	atomic.AddInt64(&d.Done, n)
	d.mu.Lock()
	d.PerLine[lineID] += n
	d.mu.Unlock()
}

func (d *Download) single(ctx context.Context, f *os.File, u string, l *Line) error {
	req, _ := http.NewRequestWithContext(ctx, "GET", u, nil)
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/131.0")
	resp, err := clientFor(l).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	buf := make([]byte, 256*1024)
	for {
		n, e := resp.Body.Read(buf)
		if n > 0 {
			if _, we := f.Write(buf[:n]); we != nil {
				return we
			}
			d.add(l.ID, int64(n))
		}
		if e == io.EOF {
			return nil
		}
		if e != nil {
			return e
		}
	}
}

type chunk struct{ from, to, tries int64 }

func (d *Download) multi(ctx context.Context, f *os.File, u string, size int64) error {
	queue := make(chan *chunk, size/chunkSize+2)
	var pending int64
	for off := int64(0); off < size; off += chunkSize {
		end := off + chunkSize - 1
		if end >= size {
			end = size - 1
		}
		queue <- &chunk{from: off, to: end}
		pending++
	}
	var left = pending
	errCh := make(chan error, 1)
	ctx, stop := context.WithCancel(ctx)
	defer stop()

	worker := func(l *Line) {
		cl := clientFor(l)
		for {
			select {
			case <-ctx.Done():
				return
			case c := <-queue:
				err := d.fetch(ctx, cl, l, f, u, c)
				if err != nil {
					if ctx.Err() != nil {
						return
					}
					c.tries++
					if c.tries > 8 {
						select {
						case errCh <- err:
						default:
						}
						stop()
						return
					}
					queue <- c // give it to any line, maybe a faster one
					time.Sleep(500 * time.Millisecond)
					if c.tries > 2 && !l.Alive {
						return // this line looks dead, stop its workers
					}
					continue
				}
				if atomic.AddInt64(&left, -1) == 0 {
					stop()
					return
				}
			}
		}
	}

	var wg sync.WaitGroup
	started := map[string]bool{}
	launch := func() {
		for _, l := range mgr.usable() {
			if started[l.ID] {
				continue
			}
			started[l.ID] = true
			for i := 0; i < mgr.cfg.Segments; i++ {
				wg.Add(1)
				go func(l *Line) { defer wg.Done(); worker(l) }(l)
			}
		}
	}
	launch()
	// new lines that come online mid-download join in
	go func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				launch()
			}
		}
	}()
	wg.Wait()
	if atomic.LoadInt64(&left) == 0 {
		return nil
	}
	select {
	case e := <-errCh:
		return e
	default:
	}
	if d.Status == "canceled" {
		return errors.New("تم الإلغاء")
	}
	return errors.New("انقطعت كل الخطوط")
}

func (d *Download) fetch(ctx context.Context, cl *http.Client, l *Line, f *os.File, u string, c *chunk) error {
	req, _ := http.NewRequestWithContext(ctx, "GET", u, nil)
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", c.from, c.to))
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/131.0")
	resp, err := cl.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	buf := make([]byte, 128*1024)
	pos := c.from
	// read timeout watchdog: a stalled line gives its chunk back
	for pos <= c.to {
		n, e := readWithTimeout(resp.Body, buf, 20*time.Second)
		if n > 0 {
			if pos+int64(n)-1 > c.to {
				n = int(c.to - pos + 1)
			}
			if _, we := f.WriteAt(buf[:n], pos); we != nil {
				return we
			}
			pos += int64(n)
			d.add(l.ID, int64(n))
		}
		if e == io.EOF {
			break
		}
		if e != nil {
			// keep what we got; the rest goes back to the queue
			c.from = pos
			return e
		}
	}
	if pos <= c.to {
		c.from = pos
		return errors.New("short read")
	}
	return nil
}

func readWithTimeout(r io.Reader, b []byte, t time.Duration) (int, error) {
	type res struct {
		n   int
		err error
	}
	ch := make(chan res, 1)
	go func() { n, e := r.Read(b); ch <- res{n, e} }()
	select {
	case x := <-ch:
		return x.n, x.err
	case <-time.After(t):
		if c, ok := r.(io.Closer); ok {
			c.Close()
		}
		x := <-ch
		if x.err == nil {
			x.err = errors.New("stalled")
		}
		return x.n, x.err
	}
}

func (dm *DLManager) tick() {
	for range time.NewTicker(time.Second).C {
		dm.mu.Lock()
		for _, d := range dm.list {
			done := atomic.LoadInt64(&d.Done)
			d.mu.Lock()
			if d.Status == "running" {
				d.Speed = d.Speed*0.4 + float64(done-d.lastDone)*0.6
			} else {
				d.Speed = 0
			}
			d.lastDone = done
			d.mu.Unlock()
		}
		dm.mu.Unlock()
	}
}

func (dm *DLManager) find(id int64) *Download {
	dm.mu.Lock()
	defer dm.mu.Unlock()
	for _, d := range dm.list {
		if d.ID == id {
			return d
		}
	}
	return nil
}

func (dm *DLManager) cancel(id int64) {
	if d := dm.find(id); d != nil {
		d.mu.Lock()
		if d.Status == "running" || d.Status == "starting" {
			d.Status = "canceled"
		}
		d.mu.Unlock()
		if d.cancel != nil {
			d.cancel()
		}
	}
}

func (dm *DLManager) remove(id int64) {
	dm.cancel(id)
	dm.mu.Lock()
	defer dm.mu.Unlock()
	out := dm.list[:0]
	for _, d := range dm.list {
		if d.ID != id {
			out = append(out, d)
		}
	}
	dm.list = out
}

func (dm *DLManager) snapshot() []map[string]any {
	dm.mu.Lock()
	defer dm.mu.Unlock()
	out := []map[string]any{}
	for _, d := range dm.list {
		d.mu.Lock()
		pl := map[string]int64{}
		for k, v := range d.PerLine {
			pl[k] = v
		}
		out = append(out, map[string]any{"id": d.ID, "url": d.URL, "name": d.Name, "path": d.Path,
			"size": d.Size, "done": atomic.LoadInt64(&d.Done), "speed": d.Speed, "status": d.Status,
			"error": d.Error, "parts": d.Parts, "perLine": pl})
		d.mu.Unlock()
	}
	return out
}

// ---------- speed test ----------

type SpeedTest struct {
	mu      sync.Mutex
	Running bool               `json:"running"`
	Results map[string]float64 `json:"results"` // Mbit/s per line
	Total   float64            `json:"total"`
	Phase   string             `json:"phase"`
}

var speedTest = &SpeedTest{Results: map[string]float64{}}

const speedURL = "https://speed.cloudflare.com/__down?bytes=100000000"

func measure(ls []*Line, dur time.Duration) (map[string]float64, float64) {
	ctx, cancel := context.WithTimeout(context.Background(), dur+4*time.Second)
	defer cancel()
	var mu sync.Mutex
	res := map[string]int64{}
	var wg sync.WaitGroup
	var startAt time.Time
	gate := make(chan struct{})
	for _, l := range ls {
		for i := 0; i < 3; i++ { // 3 streams per line to fill it
			wg.Add(1)
			go func(l *Line) {
				defer wg.Done()
				req, _ := http.NewRequestWithContext(ctx, "GET", speedURL, nil)
				resp, err := clientFor(l).Do(req)
				if err != nil {
					return
				}
				defer resp.Body.Close()
				<-gate
				buf := make([]byte, 128*1024)
				deadline := startAt.Add(dur)
				for time.Now().Before(deadline) {
					n, e := resp.Body.Read(buf)
					mu.Lock()
					res[l.ID] += int64(n)
					mu.Unlock()
					if e != nil {
						return
					}
				}
			}(l)
		}
	}
	time.Sleep(1500 * time.Millisecond) // let connections open
	startAt = time.Now()
	close(gate)
	wg.Wait()
	el := time.Since(startAt).Seconds()
	if el > dur.Seconds() {
		el = dur.Seconds()
	}
	out := map[string]float64{}
	var total float64
	for id, b := range res {
		mb := float64(b) * 8 / el / 1e6
		out[id] = mb
		total += mb
	}
	return out, total
}

func (s *SpeedTest) run() {
	s.mu.Lock()
	if s.Running {
		s.mu.Unlock()
		return
	}
	s.Running = true
	s.Results = map[string]float64{}
	s.Total = 0
	s.mu.Unlock()
	ls := mgr.usable()
	// 1) each line alone
	for _, l := range ls {
		s.mu.Lock()
		s.Phase = "line:" + l.ID
		s.mu.Unlock()
		r, _ := measure([]*Line{l}, 6*time.Second)
		mgr.mu.Lock()
		l.SpeedMbs = r[l.ID]
		mgr.mu.Unlock()
		s.mu.Lock()
		s.Results[l.ID] = r[l.ID]
		s.mu.Unlock()
	}
	// 2) all lines together
	s.mu.Lock()
	s.Phase = "all"
	s.mu.Unlock()
	_, total := measure(ls, 8*time.Second)
	s.mu.Lock()
	s.Total = total
	s.Phase = "done"
	s.Running = false
	s.mu.Unlock()
}
