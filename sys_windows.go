//go:build windows

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

const regKey = `HKCU\Software\Microsoft\Windows\CurrentVersion\Internet Settings`

func hidden(cmd *exec.Cmd) *exec.Cmd {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	return cmd
}

func regAdd(name, typ, val string) {
	hidden(exec.Command("reg", "add", regKey, "/v", name, "/t", typ, "/d", val, "/f")).Run()
}

func regQuery(name string) string {
	out, _ := hidden(exec.Command("reg", "query", regKey, "/v", name)).Output()
	for _, ln := range strings.Split(string(out), "\n") {
		f := strings.Fields(ln)
		if len(f) >= 3 && strings.EqualFold(f[0], name) {
			return strings.Join(f[2:], " ")
		}
	}
	return ""
}

var (
	wininet            = syscall.NewLazyDLL("wininet.dll")
	internetSetOptionW = wininet.NewProc("InternetSetOptionW")
)

func refreshProxy() {
	const settingsChanged, refresh = 39, 37
	internetSetOptionW.Call(0, settingsChanged, 0, 0)
	internetSetOptionW.Call(0, refresh, 0, 0)
}

// setSystemProxy turns Windows' proxy on/off. Browsers, IDM and most apps follow it.
func setSystemProxy(on bool) {
	if on {
		prevFile := filepath.Join(dataDir(), "previous-proxy.txt")
		cur := regQuery("ProxyServer")
		if _, err := os.Stat(prevFile); os.IsNotExist(err) && cur != proxyAddr {
			os.WriteFile(prevFile, []byte(regQuery("ProxyEnable")+"\n"+cur), 0644)
		}
		regAdd("ProxyServer", "REG_SZ", proxyAddr)
		regAdd("ProxyOverride", "REG_SZ", "localhost;127.*;10.*;172.16.*;192.168.*;*.local;<local>")
		regAdd("ProxyEnable", "REG_DWORD", "1")
	} else {
		regAdd("ProxyEnable", "REG_DWORD", "0")
		prevFile := filepath.Join(dataDir(), "previous-proxy.txt")
		if b, err := os.ReadFile(prevFile); err == nil {
			p := strings.SplitN(string(b), "\n", 2)
			if len(p) == 2 && strings.TrimSpace(p[1]) != "" && strings.TrimSpace(p[1]) != proxyAddr {
				regAdd("ProxyServer", "REG_SZ", strings.TrimSpace(p[1]))
				if strings.Contains(p[0], "0x1") {
					regAdd("ProxyEnable", "REG_DWORD", "1")
				}
			}
			os.Remove(prevFile)
		}
	}
	refreshProxy()
}

func systemProxyIsOurs() bool {
	return strings.Contains(regQuery("ProxyEnable"), "0x1") && strings.TrimSpace(regQuery("ProxyServer")) == proxyAddr
}

var uiCmd *exec.Cmd

func openUI(url string) {
	cands := []string{
		filepath.Join(os.Getenv("ProgramFiles(x86)"), `Microsoft\Edge\Application\msedge.exe`),
		filepath.Join(os.Getenv("ProgramFiles"), `Microsoft\Edge\Application\msedge.exe`),
		filepath.Join(os.Getenv("LocalAppData"), `Google\Chrome\Application\chrome.exe`),
		filepath.Join(os.Getenv("ProgramFiles"), `Google\Chrome\Application\chrome.exe`),
		filepath.Join(os.Getenv("ProgramFiles(x86)"), `Google\Chrome\Application\chrome.exe`),
	}
	prof := filepath.Join(dataDir(), "window")
	for _, c := range cands {
		if _, err := os.Stat(c); err == nil {
			cmd := exec.Command(c, "--app="+url, "--user-data-dir="+prof, "--window-size=1180,800",
				"--no-first-run", "--no-default-browser-check", "--disable-features=Translate", "--proxy-server=direct://")
			if cmd.Start() == nil {
				uiCmd = cmd
				return
			}
		}
	}
	hidden(exec.Command("rundll32", "url.dll,FileProtocolHandler", url)).Start()
}

func openPath(p string, selectIt bool) {
	if selectIt {
		exec.Command("explorer", "/select,", p).Start()
		return
	}
	exec.Command("explorer", p).Start()
}

func msgBox(text string) {
	u := syscall.NewLazyDLL("user32.dll").NewProc("MessageBoxW")
	t, _ := syscall.UTF16PtrFromString(text)
	c, _ := syscall.UTF16PtrFromString(appName)
	u.Call(0, uintptr(unsafe.Pointer(t)), uintptr(unsafe.Pointer(c)), 0x40)
}
