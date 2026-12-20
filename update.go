package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const releaseBase = "https://github.com/metinciris/ngsdownloader/releases"

type releaseAsset struct {
	File   string `json:"file"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}
type releaseManifest struct {
	Version string                  `json:"version"`
	Assets  map[string]releaseAsset `json:"assets"`
}

func semver(s string) ([3]int, bool) {
	var x [3]int
	s = strings.TrimPrefix(s, "v")
	p := strings.Split(s, ".")
	if len(p) != 3 {
		return x, false
	}
	for i, v := range p {
		n, e := strconv.Atoi(v)
		if e != nil || n < 0 || n > 999999 {
			return x, false
		}
		x[i] = n
	}
	return x, true
}
func newer(a, b string) bool {
	x, ok := semver(a)
	y, ok2 := semver(b)
	if !ok || !ok2 {
		return false
	}
	for i := range x {
		if x[i] != y[i] {
			return x[i] > y[i]
		}
	}
	return false
}
func fileSHA(name string) (string, error) {
	f, e := os.Open(name)
	if e != nil {
		return "", e
	}
	defer f.Close()
	h := sha256.New()
	if _, e = io.Copy(h, f); e != nil {
		return "", e
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
func trustedGitHub(u *url.URL) bool {
	h := u.Hostname()
	return u.Scheme == "https" && u.User == nil && u.Port() == "" && (h == "github.com" || h == "release-assets.githubusercontent.com" || h == "objects.githubusercontent.com" || h == "github-releases.githubusercontent.com")
}
func updaterClient() *http.Client {
	return &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(r *http.Request, v []*http.Request) error {
		if len(v) > 5 || !trustedGitHub(r.URL) {
			return errors.New("Güncelleme yönlendirme reddedildi")
		}
		return nil
	}}
}
func checkUpdate() bool {
	// Fixed trusted public project only; no credentials, share links or patient data are transmitted.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client := updaterClient()
	assetKey := runtime.GOOS + "-" + runtime.GOARCH
	req, e := http.NewRequestWithContext(ctx, "GET", releaseBase+"/latest/download/manifest.json", nil)
	if e != nil {
		return false
	}
	resp, e := client.Do(req)
	if e != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return false
	}
	b, e := io.ReadAll(io.LimitReader(resp.Body, 64<<10+1))
	resp.Body.Close()
	if e != nil || len(b) > 64<<10 {
		return false
	}
	var m releaseManifest
	if json.Unmarshal(b, &m) != nil || !newer(m.Version, version) {
		return false
	}
	a, ok := m.Assets[assetKey]
	if !ok || a.Size <= 0 || a.Size > 100<<20 || len(a.SHA256) != 64 {
		return false
	}
	if _, e = hex.DecodeString(a.SHA256); e != nil {
		return false
	}
	expectedFile := "ngsdownloader-" + assetKey
	if runtime.GOOS == "windows" {
		expectedFile += ".exe"
	}
	if a.File != expectedFile {
		return false
	}
	self, e := os.Executable()
	if e != nil {
		return false
	}
	self, e = filepath.EvalSymlinks(self)
	if e != nil {
		return false
	}
	tmp, e := os.CreateTemp(filepath.Dir(self), ".ngs-update-*"+filepath.Ext(self))
	if e != nil {
		return false
	}
	name := tmp.Name()
	success := false
	defer func() {
		tmp.Close()
		if !success {
			os.Remove(name)
		}
	}()
	downloadCtx, downloadCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer downloadCancel()
	req, e = http.NewRequestWithContext(downloadCtx, "GET", releaseBase+"/download/v"+strings.TrimPrefix(m.Version, "v")+"/"+a.File, nil)
	if e != nil {
		return false
	}
	r, e := client.Do(req)
	if e != nil {
		return false
	}
	defer r.Body.Close()
	if r.StatusCode != 200 {
		return false
	}
	h := sha256.New()
	n, e := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(r.Body, a.Size+1))
	if e != nil || n != a.Size || hex.EncodeToString(h.Sum(nil)) != strings.ToLower(a.SHA256) {
		return false
	}
	if e = tmp.Sync(); e != nil {
		return false
	}
	if e = tmp.Close(); e != nil {
		return false
	}
	if e = os.Chmod(name, 0700); e != nil {
		return false
	}
	disk, e := fileSHA(name)
	if e != nil || disk != strings.ToLower(a.SHA256) {
		return false
	}
	cmd := exec.Command(name, "--apply-update", self, "--update-sha", disk)
	// Avoid closing the active version until the staged helper has started.
	if e = cmd.Start(); e != nil {
		return false
	}
	success = true
	return true
}
func applyUpdate(target, expected string) error {
	self, e := os.Executable()
	if e != nil {
		return e
	}
	self, e = filepath.EvalSymlinks(self)
	if e != nil {
		return e
	}
	target, e = filepath.Abs(target)
	if e != nil {
		return e
	}
	if filepath.Dir(self) != filepath.Dir(target) || !strings.HasPrefix(filepath.Base(self), ".ngs-update-") || target == self || len(expected) != 64 {
		return errors.New("Geçersiz güncelleme yolu")
	}
	got, e := fileSHA(self)
	if e != nil || got != expected {
		return errors.New("Güncelleme doğrulaması başarısız")
	}
	st, e := os.Lstat(target)
	if e != nil || !st.Mode().IsRegular() {
		return errors.New("Hedef uygulama geçersiz")
	}
	temp, e := os.CreateTemp(filepath.Dir(target), ".ngs-install-")
	if e != nil {
		return e
	}
	name := temp.Name()
	defer os.Remove(name)
	src, e := os.Open(self)
	if e != nil {
		temp.Close()
		return e
	}
	_, e = io.Copy(temp, src)
	src.Close()
	if e == nil {
		e = temp.Sync()
	}
	ce := temp.Close()
	if e == nil {
		e = ce
	}
	if e != nil {
		return e
	}
	if e = os.Chmod(name, 0700); e != nil {
		return e
	}
	v, e := fileSHA(name)
	if e != nil || v != expected {
		return errors.New("Kurulum kopyası doğrulanamadı")
	}
	backup := target + ".previous-" + fmt.Sprint(time.Now().UnixNano())
	// Windows cannot rename a still-running executable. The original process exits first.
	deadline := time.Now().Add(30 * time.Second)
	for {
		e = publishNoReplace(target, backup)
		if e == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = exec.Command(target, "--no-update").Start()
			return e
		}
		time.Sleep(300 * time.Millisecond)
	}
	rollback := func() {
		if _, e := os.Stat(target); os.IsNotExist(e) {
			_ = publishNoReplace(backup, target)
		}
		_ = exec.Command(target, "--no-update").Start()
	}
	if e = publishNoReplace(name, target); e != nil {
		rollback()
		return e
	}
	disk, e := fileSHA(target)
	if e != nil || disk != expected {
		_ = os.Remove(target)
		rollback()
		return errors.New("Kurulum dosyası doğrulanamadı")
	}
	if e = exec.Command(target, "--no-update").Start(); e != nil {
		_ = os.Remove(target)
		rollback()
		return e
	}
	return nil
}
