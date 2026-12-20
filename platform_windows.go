package main

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf16"
	"unsafe"
)

var kernel32 = syscall.NewLazyDLL("kernel32.dll")
var lockFileEx = kernel32.NewProc("LockFileEx")
var moveFile = kernel32.NewProc("MoveFileW")

func lockJob(path string) (*os.File, error) {
	f, e := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return nil, e
	}
	var ov syscall.Overlapped
	r, _, err := lockFileEx.Call(f.Fd(), 3, 0, 1, 0, uintptr(unsafe.Pointer(&ov)))
	if r == 0 {
		f.Close()
		return nil, err
	}
	return f, nil
}
func publishNoReplace(from, to string) error {
	a, e := syscall.UTF16PtrFromString(from)
	if e != nil {
		return e
	}
	b, e := syscall.UTF16PtrFromString(to)
	if e != nil {
		return e
	}
	r, _, err := moveFile.Call(uintptr(unsafe.Pointer(a)), uintptr(unsafe.Pointer(b)))
	if r == 0 {
		return err
	}
	return nil
}
func openBrowser(address string) error {
	verb, e := syscall.UTF16PtrFromString("open")
	if e != nil {
		return e
	}
	target, e := syscall.UTF16PtrFromString(address)
	if e != nil {
		return e
	}
	shell := syscall.NewLazyDLL("shell32.dll").NewProc("ShellExecuteW")
	result, _, _ := shell.Call(0, uintptr(unsafe.Pointer(verb)), uintptr(unsafe.Pointer(target)), 0, 0, 1)
	if result <= 32 {
		return fmt.Errorf("ShellExecuteW: %d", result)
	}
	return nil
}

// Windows includes PowerShell and WinForms; the dialog runs locally on the user's desktop.
// Do not interpolate folder names in PowerShell code; they are provided via an environment value.
func chooseFolder(ctx context.Context, initial string) (string, error) {
	const script = `
$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = New-Object System.Text.UTF8Encoding($false)
Add-Type -AssemblyName System.Windows.Forms
$dialog = New-Object System.Windows.Forms.FolderBrowserDialog
$dialog.Description = 'NGS Downloader'
$dialog.ShowNewFolderButton = $true
if ($env:NGS_FOLDER_INITIAL -and [System.IO.Directory]::Exists($env:NGS_FOLDER_INITIAL)) {
    $dialog.SelectedPath = $env:NGS_FOLDER_INITIAL
}
$owner = New-Object System.Windows.Forms.Form
$owner.ShowInTaskbar = $false
$owner.TopMost = $true
$owner.Opacity = 0
try {
    $owner.Show()
    if ($dialog.ShowDialog($owner) -eq [System.Windows.Forms.DialogResult]::OK) {
        [Console]::Write($dialog.SelectedPath)
    }
} finally {
    $dialog.Dispose()
    $owner.Dispose()
}
`
	u := utf16.Encode([]rune(script))
	encoded := make([]byte, len(u)*2)
	for i, v := range u {
		binary.LittleEndian.PutUint16(encoded[i*2:], v)
	}
	root := os.Getenv("SystemRoot")
	if root == "" {
		return "", fmt.Errorf("Windows SystemRoot bulunamadı")
	}
	exe := filepath.Join(root, "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
	cmd := exec.CommandContext(ctx, exe, "-NoProfile", "-NonInteractive", "-STA", "-EncodedCommand", base64.StdEncoding.EncodeToString(encoded))
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	cmd.Env = append(os.Environ(), "NGS_FOLDER_INITIAL="+initial)
	b, e := cmd.Output()
	if e != nil {
		return "", e
	}
	return strings.TrimPrefix(string(b), "\ufeff"), nil
}
