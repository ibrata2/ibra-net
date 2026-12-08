package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// One port speaks both SOCKS5 and HTTP proxy. Every new connection leaves from a line chosen by the manager.

type peekConn struct {
	net.Conn
	r *bufio.Reader
}

func (p *peekConn) Read(b []byte) (int, error) { return p.r.Read(b) }

func closeWrite(c net.Conn) {
	for i := 0; i < 4 && c != nil; i++ {
		switch v := c.(type) {
		case *net.TCPConn:
			v.CloseWrite()
			return
		case *peekConn:
			c = v.Conn
		case *countConn:
			c = v.Conn
		default:
			return
		}
	}
}

type chanListener struct {
	ch   chan net.Conn
	addr net.Addr
	once sync.Once
	done chan struct{}
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l *chanListener) Close() error   { l.once.Do(func() { close(l.done) }); return nil }
func (l *chanListener) Addr() net.Addr { return l.addr }

var transports sync.Map // lineID -> *http.Transport

func transportFor(l *Line) *http.Transport {
	if t, ok := transports.Load(l.ID); ok {
		return t.(*http.Transport)
	}
	t := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialVia(ctx, l, addr)
		},
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     60 * time.Second,
		DisableCompression:  true,
	}
	transports.Store(l.ID, t)
	return t
}

func startProxy(addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	httpL := &chanListener{ch: make(chan net.Conn, 64), addr: ln.Addr(), done: make(chan struct{})}
	srv := &http.Server{Handler: http.HandlerFunc(httpProxy), ReadHeaderTimeout: 30 * time.Second}
	go srv.Serve(httpL)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				if errors.Is(err, net.ErrClosed) {
					return
				}
				time.Sleep(50 * time.Millisecond)
				continue
			}
			go func(c net.Conn) {
				br := bufio.NewReader(c)
				c.SetReadDeadline(time.Now().Add(20 * time.Second))
				b, err := br.Peek(1)
				c.SetReadDeadline(time.Time{})
				if err != nil {
					c.Close()
					return
				}
				pc := &peekConn{Conn: c, r: br}
				if b[0] == 0x05 {
					handleSocks5(pc)
					return
				}
				httpL.ch <- pc
			}(c)
		}
	}()
	return nil
}

func pipe(a, b net.Conn) {
	done := make(chan struct{}, 2)
	cp := func(dst, src net.Conn) {
		buf := make([]byte, 64*1024)
		io.CopyBuffer(dst, src, buf)
		closeWrite(dst)
		done <- struct{}{}
	}
	go cp(a, b)
	go cp(b, a)
	<-done
	// give the other direction a moment, then close both
	t := time.NewTimer(30 * time.Second)
	select {
	case <-done:
	case <-t.C:
	}
	t.Stop()
	a.Close()
	b.Close()
}

func handleSocks5(c net.Conn) {
	defer func() { recover() }()
	c.SetDeadline(time.Now().Add(30 * time.Second))
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(c, hdr); err != nil {
		c.Close()
		return
	}
	methods := make([]byte, int(hdr[1]))
	io.ReadFull(c, methods)
	c.Write([]byte{5, 0}) // no auth
	req := make([]byte, 4)
	if _, err := io.ReadFull(c, req); err != nil || req[1] != 1 { // only CONNECT
		c.Write([]byte{5, 7, 0, 1, 0, 0, 0, 0, 0, 0})
		c.Close()
		return
	}
	var host string
	switch req[3] {
	case 1:
		ip := make([]byte, 4)
		io.ReadFull(c, ip)
		host = net.IP(ip).String()
	case 3:
		ln := make([]byte, 1)
		io.ReadFull(c, ln)
		name := make([]byte, int(ln[0]))
		io.ReadFull(c, name)
		host = string(name)
	case 4:
		ip := make([]byte, 16)
		io.ReadFull(c, ip)
		host = net.IP(ip).String()
	default:
		c.Close()
		return
	}
	pb := make([]byte, 2)
	io.ReadFull(c, pb)
	port := binary.BigEndian.Uint16(pb)
	target := net.JoinHostPort(host, strconv.Itoa(int(port)))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	up, err := mgr.dialSmart(ctx, target)
	cancel()
	if err != nil {
		c.Write([]byte{5, 4, 0, 1, 0, 0, 0, 0, 0, 0})
		c.Close()
		return
	}
	c.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
	c.SetDeadline(time.Time{})
	pipe(c, up)
}

var hopHeaders = []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
	"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

func httpProxy(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", 500)
			return
		}
		target := r.Host
		if !strings.Contains(target, ":") {
			target += ":443"
		}
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		up, err := mgr.dialSmart(ctx, target)
		cancel()
		if err != nil {
			http.Error(w, "IBRA NET: "+err.Error(), http.StatusBadGateway)
			return
		}
		cc, buf, err := hj.Hijack()
		if err != nil {
			up.Close()
			return
		}
		cc.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
		if buf != nil && buf.Reader.Buffered() > 0 {
			pending := make([]byte, buf.Reader.Buffered())
			buf.Read(pending)
			up.Write(pending)
		}
		pipe(cc, up)
		return
	}
	if !r.URL.IsAbs() {
		// direct visit to the proxy port
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintf(w, "%s %s proxy is running\n", appName, appVer)
		return
	}
	out := r.Clone(r.Context())
	out.RequestURI = ""
	for _, h := range hopHeaders {
		out.Header.Del(h)
	}
	host := r.URL.Hostname()
	tried := map[string]bool{}
	var resp *http.Response
	var err error = errNoLine
	for i := 0; i < 3; i++ {
		l := mgr.pick(host, tried)
		if l == nil {
			break
		}
		tried[l.ID] = true
		resp, err = transportFor(l).RoundTrip(out)
		if err == nil {
			break
		}
		if r.Body != nil && r.ContentLength != 0 {
			break // body already consumed, can't retry
		}
	}
	if err != nil {
		http.Error(w, "IBRA NET: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for _, h := range hopHeaders {
		resp.Header.Del(h)
	}
	for k, vv := range resp.Header {
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	buf := make([]byte, 64*1024)
	fl, _ := w.(http.Flusher)
	for {
		n, e := resp.Body.Read(buf)
		if n > 0 {
			if _, we := w.Write(buf[:n]); we != nil {
				return
			}
			if fl != nil {
				fl.Flush()
			}
		}
		if e != nil {
			return
		}
	}
}
