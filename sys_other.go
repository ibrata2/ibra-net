//go:build !windows

package main

import (
	"fmt"
	"os/exec"
)

func setSystemProxy(on bool)    { fmt.Println("system proxy:", on) }
func systemProxyIsOurs() bool   { return false }
func openUI(url string)         { fmt.Println("UI:", url) }
func openPath(p string, s bool) { exec.Command("xdg-open", p).Start() }
func msgBox(text string)        { fmt.Println(text) }
