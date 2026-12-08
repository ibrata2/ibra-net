package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const (
	appName   = "IBRA NET"
	appVer    = "1.0.1"
	proxyAddr = "127.0.0.1:8899"
	uiAddr    = "127.0.0.1:8898"
)

type Config struct {
	mu          sync.Mutex
	Mode        string   `json:"mode"`        // smart | round
	Boost       bool     `json:"boost"`       // system proxy on
	Disabled    []string `json:"disabled"`    // line IDs or adapter names turned off
	StickySites []string `json:"stickySites"` // sites kept on one line
	Segments    int      `json:"segments"`    // download parts per line
	DownloadDir string   `json:"downloadDir"`
	Lang        string   `json:"lang"`
	path        string
}

func defaultSticky() []string {
	return []string{"instagram.com", "facebook.com", "fbcdn.net", "whatsapp.com", "whatsapp.net",
		"tiktok.com", "snapchat.com", "x.com", "twitter.com", "telegram.org", "t.me",
		"google.com", "googleapis.com", "gstatic.com", "youtube.com", "accounts.google.com",
		"microsoft.com", "live.com", "apple.com", "icloud.com", "paypal.com", "zaincash.iq", "qi.iq"}
}

func dataDir() string {
	d, err := os.UserConfigDir()
	if err != nil {
		d = "."
	}
	d = filepath.Join(d, appName)
	os.MkdirAll(d, 0755)
	return d
}

func loadConfig() *Config {
	home, _ := os.UserHomeDir()
	c := &Config{Mode: "smart", Boost: false, Segments: 4, Lang: "ar",
		StickySites: defaultSticky(),
		DownloadDir: filepath.Join(home, "Downloads", appName)}
	c.path = filepath.Join(dataDir(), "config.json")
	if b, err := os.ReadFile(c.path); err == nil {
		json.Unmarshal(b, c)
	}
	if c.Segments < 1 || c.Segments > 16 {
		c.Segments = 4
	}
	if c.Mode != "round" {
		c.Mode = "smart"
	}
	return c
}

func (c *Config) save() {
	c.mu.Lock()
	defer c.mu.Unlock()
	b, _ := json.MarshalIndent(c, "", "  ")
	os.WriteFile(c.path, b, 0644)
}

func (c *Config) isDisabled(id, name string) bool {
	for _, d := range c.Disabled {
		if d == id || d == name {
			return true
		}
	}
	return false
}

func (c *Config) isSticky(host string) bool {
	host = strings.ToLower(host)
	for _, s := range c.StickySites {
		s = strings.ToLower(strings.TrimSpace(s))
		if s != "" && (host == s || strings.HasSuffix(host, "."+s)) {
			return true
		}
	}
	return false
}
