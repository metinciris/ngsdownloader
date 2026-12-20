package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var version = "0.1.3"

//go:embed web/index.html
var indexHTML string
var page = template.Must(template.New("index").Parse(indexHTML))

type app struct {
	mu                  sync.Mutex
	current             *job
	gate                *limiter
	origin, host, token string
	picking             atomic.Bool
	pickFolder          func(context.Context, string) (string, error)
	run                 func(context.Context, *job, share, string)
}

func newApp(host string) *app {
	b := make([]byte, 32)
	if _, e := rand.Read(b); e != nil {
		panic(e)
	}
	return &app{gate: persistentLimiter(), host: host, origin: "http://" + host, token: hex.EncodeToString(b), pickFolder: chooseFolder, run: runJob}
}
func (a *app) guarded(w http.ResponseWriter, r *http.Request) bool {
	if r.Host != a.host {
		http.Error(w, "Geçersiz yerel adres", http.StatusForbidden)
		return false
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
	return true
}
func (a *app) authorized(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != "POST" || r.Header.Get("Origin") != a.origin || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-NGS-Token")), []byte(a.token)) != 1 {
		http.Error(w, "Yetkisiz yerel istek", http.StatusForbidden)
		return false
	}
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		http.Error(w, "JSON gerekli", http.StatusUnsupportedMediaType)
		return false
	}
	return true
}
func sendJSON(w http.ResponseWriter, x any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(x)
}
func decodeJSON(w http.ResponseWriter, r *http.Request, x any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	return d.Decode(x)
}
func modeOK(n int) bool { return n >= 0 && n <= 4 }
func busy(j *job) bool {
	if j == nil {
		return false
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.state == "Taranıyor" || j.state == "İndiriliyor"
}

// Inspect only local directory metadata before initiating any remote request.
// Existing destination contents or a previous state directory require explicit consent.
func destinationStatus(dest string) (containsFiles, previousState bool, err error) {
	root := filepath.Clean(dest)
	st, e := os.Stat(root)
	if e == nil {
		if !st.IsDir() {
			return false, false, errors.New("Hedef bir klasör değil")
		}
		root, e = filepath.EvalSymlinks(root)
		if e != nil {
			return false, false, e
		}
		f, e := os.Open(root)
		if e != nil {
			return false, false, e
		}
		entries, readErr := f.ReadDir(1)
		f.Close()
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return false, false, readErr
		}
		containsFiles = len(entries) > 0
	} else if !os.IsNotExist(e) {
		return false, false, e
	} else {
		// Resolve a present (possibly symlinked) parent before looking for previous state.
		if parent, e := filepath.EvalSymlinks(filepath.Dir(root)); e == nil {
			root = filepath.Join(parent, filepath.Base(root))
		}
	}
	st, e = os.Stat(transferStateDir(root))
	if e == nil {
		if !st.IsDir() {
			return false, false, errors.New("Aktarım kayıt yolu klasör değil")
		}
		previousState = true
	} else if !os.IsNotExist(e) {
		return false, false, e
	}
	return containsFiles, previousState, nil
}

func (a *app) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !a.guarded(w, r) {
		return
	}
	switch r.URL.Path {
	case "/":
		if r.Method != "GET" {
			http.Error(w, "GET gerekli", 405)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		page.Execute(w, struct{ Token, Version string }{a.token, version})
	case "/api/status":
		if r.Method != "GET" || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-NGS-Token")), []byte(a.token)) != 1 {
			http.Error(w, "Yetkisiz", 403)
			return
		}
		a.mu.Lock()
		j := a.current
		a.mu.Unlock()
		if j == nil {
			sendJSON(w, statusView{Version: version, State: "Hazır", Message: "Paylaşım bağlantısı ve hedef klasörü girin", Limit: 2, Files: []fileStatus{}})
			return
		}
		sendJSON(w, j.snapshot())
	case "/api/folder":
		if !a.authorized(w, r) {
			return
		}
		var req struct {
			Initial string `json:"initial"`
		}
		if e := decodeJSON(w, r, &req); e != nil {
			http.Error(w, "Geçersiz klasör isteği", 400)
			return
		}
		if !a.picking.CompareAndSwap(false, true) {
			http.Error(w, "Klasör seçim penceresi zaten açık", 409)
			return
		}
		defer a.picking.Store(false)
		// A native dialog may take longer than the ordinary request timeout.
		_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
		defer cancel()
		path, e := a.pickFolder(ctx, req.Initial)
		if e != nil {
			http.Error(w, "Klasör seçici açılamadı veya zaman aşımına uğradı. Yolu elle girebilirsiniz.", 500)
			return
		}
		if path != "" && !filepath.IsAbs(path) {
			http.Error(w, "Geçersiz klasör", 400)
			return
		}
		sendJSON(w, map[string]string{"path": path})
	case "/api/start":
		if !a.authorized(w, r) {
			return
		}
		var req struct {
			Share           string `json:"share"`
			Password        string `json:"password"`
			Dest            string `json:"dest"`
			Mode            int    `json:"mode"`
			ConfirmExisting bool   `json:"confirm_existing"`
		}
		if e := decodeJSON(w, r, &req); e != nil || !modeOK(req.Mode) || !filepath.IsAbs(req.Dest) {
			http.Error(w, "Geçerli bağlantı modu ve mutlak hedef klasör gerekli", 400)
			return
		}
		s, e := parseShare(req.Share, req.Password)
		if e != nil {
			http.Error(w, e.Error(), 400)
			return
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		if busy(a.current) {
			http.Error(w, "Aktif iş var; mevcut işi güvenli durdurun", 409)
			return
		}
		dest := filepath.Clean(req.Dest)
		hasFiles, hasState, e := destinationStatus(dest)
		if e != nil {
			http.Error(w, "Hedef klasör veya önceki aktarım kayıtları kontrol edilemedi", 400)
			return
		}
		if (hasFiles || hasState) && !req.ConfirmExisting {
			sendJSON(w, map[string]bool{"ok": false, "confirmation_required": true, "existing_files": hasFiles, "previous_state": hasState})
			return
		}
		ctx, cancel := context.WithCancel(context.Background())
		a.gate.set(req.Mode)
		j := &job{state: "Taranıyor", message: "Uzak dosyalar listeleniyor", files: map[string]fileStatus{}, gate: a.gate, cancel: cancel}
		a.current = j
		go a.run(ctx, j, s, dest)
		sendJSON(w, map[string]bool{"ok": true})
	case "/api/mode":
		if !a.authorized(w, r) {
			return
		}
		var req struct {
			Mode int `json:"mode"`
		}
		if e := decodeJSON(w, r, &req); e != nil || !modeOK(req.Mode) {
			http.Error(w, "Bağlantı seçimi geçersiz", 400)
			return
		}
		a.mu.Lock()
		j := a.current
		a.mu.Unlock()
		if busy(j) {
			j.gate.set(req.Mode)
		}
		sendJSON(w, map[string]bool{"ok": true})
	case "/api/stop":
		if !a.authorized(w, r) {
			return
		}
		a.mu.Lock()
		j := a.current
		a.mu.Unlock()
		if busy(j) {
			j.cancel()
		}
		sendJSON(w, map[string]bool{"ok": true})
	default:
		http.NotFound(w, r)
	}
}
func main() {
	noUpdate := flag.Bool("no-update", false, "Güncelleme kontrolü yapma")
	noBrowser := flag.Bool("no-browser", false, "Tarayıcı otomatik açılmasın")
	apply := flag.String("apply-update", "", "Güncelleme hedefi")
	expected := flag.String("update-sha", "", "Beklenen güncelleme SHA-256")
	flag.Parse()
	if *apply != "" {
		if e := applyUpdate(*apply, *expected); e != nil {
			log.Print("Güncelleme kurulamadı; önceki sürüm korunuyor")
		}
		return
	}
	if !*noUpdate {
		fmt.Println("Güncelleme kontrol ediliyor…")
		if checkUpdate() {
			return
		}
	}
	ln, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		log.Fatal("Yerel panel açılamadı")
	}
	a := newApp(ln.Addr().String())
	server := &http.Server{Handler: a, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
	fmt.Printf("NGS Downloader Web %s\nYerel panel: %s\nTarayıcı kapansa da işlem devam eder. Güvenli durdurmak için paneli kullanın.\n", version, a.origin)
	if !*noBrowser {
		go func() {
			if err := openBrowser(a.origin); err != nil {
				log.Printf("Tarayıcı açılamadı. Bu adresi tarayıcıda açın: %s", a.origin)
			}
		}()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	go func() {
		<-ctx.Done()
		a.mu.Lock()
		j := a.current
		a.mu.Unlock()
		if busy(j) {
			j.cancel()
			for i := 0; i < 30 && busy(j); i++ {
				time.Sleep(time.Second)
			}
		}
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		server.Shutdown(c)
	}()
	if e = server.Serve(ln); e != nil && !errors.Is(e, http.ErrServerClosed) {
		log.Fatal("Yerel panel durdu")
	}
}
