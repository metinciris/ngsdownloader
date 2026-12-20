package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// One shared request gate, including directory listing, data and retries.
type limiter struct {
	mu                            sync.Mutex
	active, limit, requested      int
	until, stableSince, lastTrial time.Time
	baseline                      float64
	trial                         bool
	cooldownFile                  string
}

func newLimiter(mode int) *limiter { l := &limiter{stableSince: time.Now()}; l.set(mode); return l }

// Persist only a server cooldown timestamp, never a URL or a patient identifier.
func persistentLimiter() *limiter {
	l := newLimiter(0)
	dir, e := os.UserConfigDir()
	if e != nil {
		return l
	}
	dir = filepath.Join(dir, "NGSDownloader")
	if os.MkdirAll(dir, 0700) != nil {
		return l
	}
	l.cooldownFile = filepath.Join(dir, "cooldown.txt")
	if b, e := os.ReadFile(l.cooldownFile); e == nil {
		if n, e := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); e == nil && time.Unix(n, 0).After(time.Now()) {
			l.until = time.Unix(n, 0)
			l.limit = 1
			l.stableSince = l.until
		}
	}
	return l
}
func (l *limiter) set(mode int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.requested = mode
	l.trial = false
	if time.Now().Before(l.until) {
		l.limit = 1
		return
	}
	if mode == 0 {
		l.limit = 2
	} else {
		l.limit = mode
	}
	l.stableSince = time.Now()
}
func (l *limiter) block(retry time.Duration) {
	if retry < 10*time.Minute {
		retry = 10 * time.Minute
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if u := time.Now().Add(retry); u.After(l.until) {
		l.until = u
		if l.cooldownFile != "" {
			_ = os.WriteFile(l.cooldownFile, []byte(strconv.FormatInt(l.until.Unix()+1, 10)), 0600)
		}
	}
	l.limit = 1
	l.trial = false
	l.stableSince = l.until
}
func (l *limiter) problem() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.limit = 1
	l.trial = false
	l.stableSince = time.Now()
}
func (l *limiter) wait(ctx context.Context) error {
	for {
		l.mu.Lock()
		until := l.until
		l.mu.Unlock()
		d := time.Until(until)
		if d <= 0 {
			return ctx.Err()
		}
		if d > time.Second {
			d = time.Second
		}
		if e := sleep(ctx, d); e != nil {
			return e
		}
	}
}
func (l *limiter) acquire(ctx context.Context) error {
	for {
		l.mu.Lock()
		if !time.Now().Before(l.until) && l.active < l.limit {
			l.active++
			l.mu.Unlock()
			return nil
		}
		l.mu.Unlock()
		if e := sleep(ctx, 250*time.Millisecond); e != nil {
			return e
		}
	}
}
func (l *limiter) release() { l.mu.Lock(); l.active--; l.mu.Unlock() }
func (l *limiter) measure(speed float64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.trial && now.Sub(l.lastTrial) > 3*time.Minute && l.active != l.limit {
		l.limit = 2
		l.trial = false
		l.stableSince = now
		l.lastTrial = now
	}
	if now.Before(l.until) || l.active != l.limit || speed <= 0 {
		return
	}
	if l.trial && now.Sub(l.lastTrial) >= 90*time.Second {
		if speed < l.baseline*1.10 {
			l.limit = 2
		}
		l.trial = false
		l.stableSince = now
		l.lastTrial = now
		return
	}
	if l.limit == 1 && now.Sub(l.stableSince) > 10*time.Minute {
		if l.requested == 1 {
			return
		}
		l.limit = 2
		l.stableSince = now
		return
	}
	if l.requested == 0 && l.limit == 2 && !l.trial && now.Sub(l.stableSince) > 3*time.Minute && now.Sub(l.lastTrial) > 15*time.Minute {
		l.baseline = speed
		l.limit = 3
		l.trial = true
		l.lastTrial = now
	}
}
func (l *limiter) state() (int, int, int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.active, l.limit, l.until.Unix()
}
func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
func retryAfter(v string) time.Duration {
	if n, e := strconv.ParseInt(strings.TrimSpace(v), 10, 64); e == nil && n >= 0 && n < 31536000 {
		return time.Duration(n) * time.Second
	}
	if t, e := http.ParseTime(v); e == nil && t.After(time.Now()) {
		return time.Until(t)
	}
	return 0
}

type fileStatus struct {
	Rel    string `json:"file"`
	Size   int64  `json:"size"`
	Bytes  int64  `json:"bytes"`
	State  string `json:"state"`
	SHA    string `json:"sha256,omitempty"`
	Source bool   `json:"source_verified"`
	Note   string `json:"note,omitempty"`
}
type statusView struct {
	Version   string       `json:"version"`
	State     string       `json:"state"`
	Message   string       `json:"message"`
	Total     int64        `json:"total"`
	Done      int64        `json:"done"`
	Speed     float64      `json:"speed"`
	Active    int          `json:"active"`
	Limit     int          `json:"limit"`
	WaitUntil int64        `json:"wait_until"`
	Files     []fileStatus `json:"files"`
}
type job struct {
	mu             sync.Mutex
	state, message string
	files          map[string]fileStatus
	gate           *limiter
	netBytes       atomic.Int64
	rate           float64
	cancel         context.CancelFunc
}

func (j *job) setFile(s fileStatus) { j.mu.Lock(); j.files[s.Rel] = s; j.mu.Unlock() }
func (j *job) updateFile(rel string, n int64) {
	j.mu.Lock()
	s := j.files[rel]
	s.Bytes = n
	s.State = "İndiriliyor"
	j.files[rel] = s
	j.mu.Unlock()
}
func (j *job) setState(s, m string) { j.mu.Lock(); j.state = s; j.message = m; j.mu.Unlock() }
func (j *job) snapshot() statusView {
	j.mu.Lock()
	v := statusView{Version: version, State: j.state, Message: j.message, Speed: j.rate, Files: []fileStatus{}}
	for _, s := range j.files {
		v.Total += s.Size
		v.Done += s.Bytes
		v.Files = append(v.Files, s)
	}
	j.mu.Unlock()
	sort.Slice(v.Files, func(a, b int) bool { return v.Files[a].Rel < v.Files[b].Rel })
	if j.gate != nil {
		v.Active, v.Limit, v.WaitUntil = j.gate.state()
	}
	return v
}
func (j *job) track(ctx context.Context) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	last := j.netBytes.Load()
	ts := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			n := j.netBytes.Load()
			speed := float64(n-last) / now.Sub(ts).Seconds()
			j.mu.Lock()
			if j.rate <= 0 {
				j.rate = speed
			} else {
				j.rate = .65*j.rate + .35*speed
			}
			rate := j.rate
			j.mu.Unlock()
			j.gate.measure(rate)
			last = n
			ts = now
		}
	}
}

type countedWriter struct {
	w  io.Writer
	fn func(int64)
}

func (w countedWriter) Write(p []byte) (int, error) {
	n, e := w.w.Write(p)
	w.fn(int64(n))
	return n, e
}

type retryErr struct {
	msg  string
	rate bool
}

func (e retryErr) Error() string { return e.msg }
func verifyRange(resp *http.Response, offset, total int64) error {
	if resp.Header.Get("Content-Encoding") != "" && resp.Header.Get("Content-Encoding") != "identity" {
		return errors.New("Sıkıştırılmış HTTP taşıma kodlaması reddedildi")
	}
	if offset == 0 {
		if resp.StatusCode != 200 {
			return fmt.Errorf("Beklenmeyen HTTP %d", resp.StatusCode)
		}
	} else {
		if resp.StatusCode != 206 {
			return errors.New("Sunucu Range devamını kabul etmedi; parça korunuyor")
		}
		expected := fmt.Sprintf("bytes %d-%d/%d", offset, total-1, total)
		if resp.Header.Get("Content-Range") != expected {
			return errors.New("Content-Range uyuşmuyor; parça korunuyor")
		}
	}
	if resp.ContentLength >= 0 && resp.ContentLength != total-offset {
		return errors.New("Content-Length uyuşmuyor")
	}
	return nil
}
func transfer(ctx context.Context, client *http.Client, j *job, ep endpoint, rf remoteFile, part *os.File, c *checkpoint, dir string) error {
	offset := c.offset()
	if offset == rf.Size && c.Complete {
		return nil
	}
	if offset > 0 && !strongETag(rf.ETag) && len(rf.Hashes) == 0 {
		return errors.New("Kaynak checksum veya güçlü ETag yok; güvenli devam mümkün değil, parça korunuyor")
	}
	if e := j.gate.acquire(ctx); e != nil {
		return e
	}
	defer j.gate.release()
	req, e := request(ctx, "GET", rf.URL, ep, nil)
	if e != nil {
		return e
	}
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
		if strongETag(rf.ETag) {
			req.Header.Set("If-Range", rf.ETag)
		}
	}
	// A stalled body must be closed and retried instead of hanging forever.
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	resp, e := client.Do(req.WithContext(rctx))
	if e != nil {
		return retryErr{"Aktarım bağlantısı kesildi", false}
	}
	defer resp.Body.Close()
	if resp.StatusCode == 429 || resp.StatusCode == 503 {
		j.gate.block(retryAfter(resp.Header.Get("Retry-After")))
		return retryErr{fmt.Sprintf("Sunucu koruması HTTP %d", resp.StatusCode), true}
	}
	if resp.StatusCode >= 500 {
		return retryErr{fmt.Sprintf("Sunucu HTTP %d", resp.StatusCode), false}
	}
	if e = verifyRange(resp, offset, rf.Size); e != nil {
		return e
	}
	if tag := resp.Header.Get("ETag"); rf.ETag != "" && tag != "" && tag != rf.ETag {
		return errors.New("Kaynak ETag değişti; parça korunuyor")
	}
	var last atomic.Int64
	last.Store(time.Now().UnixNano())
	watchdogDone := make(chan struct{})
	defer close(watchdogDone)
	go func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-watchdogDone:
				return
			case <-t.C:
				if time.Since(time.Unix(0, last.Load())) > 3*time.Minute {
					cancel()
					return
				}
			}
		}
	}()
	// Coalesce TLS/body reads into larger disk writes without changing 64 MiB checkpoints.
	// Only one bounded buffer per active connection; no extra network connections.
	buffered := bufio.NewWriterSize(io.Discard, 512<<10)
	for offset < rf.Size {
		count := rf.Size - offset
		if count > blockSize {
			count = blockSize
		}
		h := sha256.New()
		w := countedWriter{w: io.MultiWriter(part, h), fn: func(n int64) { last.Store(time.Now().UnixNano()); j.netBytes.Add(n) }}
		buffered.Reset(w)
		n, e := io.CopyN(buffered, resp.Body, count)
		if e == nil && n == count {
			if err := buffered.Flush(); err != nil {
				return fmt.Errorf("Disk yazımı başarısız: %w", err)
			}
		} else {
			buffered.Reset(io.Discard)
		}
		if e != nil || n != count {
			if te := part.Truncate(offset); te != nil {
				return errors.New("Disk kesinti kaydı güvenli biçimde kısaltılamadı")
			}
			if te := part.Sync(); te != nil {
				return te
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return retryErr{"Aktarım yarıda kesildi; son kayıtlı blok korunuyor", false}
		}
		if e = part.Sync(); e != nil {
			return fmt.Errorf("Disk yazımı doğrulanamadı: %w", e)
		}
		c.Blocks = append(c.Blocks, blockRecord{count, hex.EncodeToString(h.Sum(nil))})
		if e = saveCheckpoint(dir, c); e != nil {
			return fmt.Errorf("Checkpoint kaydedilemedi: %w", e)
		}
		offset += count
		j.updateFile(rf.Rel, offset)
	}
	// A chunked HTTP response cannot silently contain extra bytes.
	var one [1]byte
	n, e := io.ReadFull(resp.Body, one[:])
	if n != 0 || e != io.EOF {
		return errors.New("Kaynak beklenen boyutu aşmış veya akış sonu doğrulanamadı")
	}
	c.Complete = true
	return saveCheckpoint(dir, c)
}

// A small file left by another downloader has no local checkpoint. Compare
// with the current source without touching the target or retransferring large reads.
const smallReferenceLimit int64 = 2 << 20

func readSmallReference(ctx context.Context, client *http.Client, j *job, ep endpoint, rf remoteFile) ([]byte, error) {
	if rf.Size < 0 || rf.Size > smallReferenceLimit {
		return nil, errors.New("Karşılaştırma dosyası boyut sınırını aşıyor")
	}
	if e := j.gate.acquire(ctx); e != nil {
		return nil, e
	}
	defer j.gate.release()
	rctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	req, e := request(rctx, "GET", rf.URL, ep, nil)
	if e != nil {
		return nil, e
	}
	resp, e := client.Do(req)
	if e != nil {
		return nil, retryErr{"Kaynak karşılaştırma bağlantısı kesildi", false}
	}
	defer resp.Body.Close()
	if resp.StatusCode == 429 || resp.StatusCode == 503 {
		j.gate.block(retryAfter(resp.Header.Get("Retry-After")))
		return nil, retryErr{fmt.Sprintf("Sunucu koruması HTTP %d", resp.StatusCode), true}
	}
	if resp.StatusCode >= 500 {
		return nil, retryErr{fmt.Sprintf("Sunucu HTTP %d", resp.StatusCode), false}
	}
	if e = verifyRange(resp, 0, rf.Size); e != nil {
		return nil, e
	}
	if tag := resp.Header.Get("ETag"); rf.ETag != "" && tag != "" && tag != rf.ETag {
		return nil, errors.New("Kaynak ETag değişti; mevcut dosya korunuyor")
	}
	data, e := io.ReadAll(io.LimitReader(resp.Body, rf.Size+1))
	j.netBytes.Add(int64(len(data)))
	if e != nil || int64(len(data)) < rf.Size {
		return nil, retryErr{"Kaynak karşılaştırma aktarımı eksik", false}
	}
	if int64(len(data)) != rf.Size {
		return nil, errors.New("Kaynak beklenen boyutu aştı")
	}
	return data, nil
}

func compareExistingSmall(ctx context.Context, client *http.Client, j *job, ep endpoint, rf remoteFile, target string) (string, error) {
	// Use exactly the same shared connection limiter and backoff as normal downloads.
	for n := 0; n < 6; n++ {
		if e := ctx.Err(); e != nil {
			return "", e
		}
		data, e := readSmallReference(ctx, client, j, ep, rf)
		if e == nil {
			// This is an independent full-source comparison, not an inferred checksum.
			// Keep the original remote metadata/checkpoint identity unchanged.
			h := sha256.Sum256(data)
			ref := rf
			ref.Hashes = map[string]string{"sha256": hex.EncodeToString(h[:])}
			sha, _, err := verifyFile(ctx, target, ref, nil)
			if err != nil {
				return "", fmt.Errorf("Mevcut dosya kaynakla eşleşmedi; üzerine yazılmadı: %w", err)
			}
			return sha, nil
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		var transient retryErr
		if !errors.As(e, &transient) {
			return "", e
		}
		if n == 5 {
			return "", errors.New("Kaynak karşılaştırma tekrar sınırı doldu; mevcut dosya korundu")
		}
		if !transient.rate {
			j.gate.problem()
			if e = sleep(ctx, time.Duration(1<<n)*time.Second); e != nil {
				return "", e
			}
		}
	}
	return "", errors.New("Kaynak karşılaştırma tamamlanamadı")
}

func downloadOne(ctx context.Context, client *http.Client, j *job, ep endpoint, rf remoteFile, root, state, source string, metadata bool) (fileStatus, error) {
	out := fileStatus{Rel: rf.Rel, Size: rf.Size, State: "Bekliyor"}
	target, e := safeTarget(root, rf.Rel)
	if e != nil {
		return out, e
	}
	d := filepath.Join(state, digestString(strings.ToLower(rf.Rel)))
	if e = os.MkdirAll(d, 0700); e != nil {
		return out, e
	}
	partPath := filepath.Join(d, "payload.part")
	c, has, e := loadCheckpoint(d)
	if e != nil {
		return out, e
	}
	if has && !checkpointMatches(c, source, rf) {
		return out, errors.New("Uzak kaynak değişti; önceki kayıt ve parça korunuyor")
	}
	if st, e := os.Lstat(target); e == nil {
		if !st.Mode().IsRegular() {
			return out, errors.New("Hedef normal dosya değil")
		}
		var blocks []blockRecord
		if has && c.Complete && c.offset() == rf.Size {
			blocks = c.Blocks
			if rf.Size == 0 {
				blocks = []blockRecord{}
			}
		}
		if len(rf.Hashes) == 0 && (blocks == nil || metadata && !strongETag(rf.ETag)) {
			if st.Size() != rf.Size {
				return out, errors.New("Mevcut dosya kaynak boyutuyla uyuşmuyor; üzerine yazılmadı")
			}
			if rf.Size > smallReferenceLimit || (!metadata && isGzip(rf.Rel)) {
				return out, errors.New("Mevcut dosyanın kaynak checksum/checkpoint kaydı yok; üzerine yazılmadı")
			}
			out.State = "Kaynakla karşılaştırılıyor"
			j.setFile(out)
			sha, err := compareExistingSmall(ctx, client, j, ep, rf, target)
			if err != nil {
				return out, err
			}
			out.Bytes = rf.Size
			out.SHA = sha
			out.Source = true
			out.State = "Doğrulandı"
			out.Note = "Mevcut küçük dosya kaynakla birebir eşleşti"
			return out, nil
		}
		sha, verified, e := verifyFile(ctx, target, rf, blocks)
		if e != nil {
			return out, fmt.Errorf("Mevcut dosya doğrulanamadı; üzerine yazılmadı: %w", e)
		}
		out.Bytes = rf.Size
		out.SHA = sha
		out.Source = verified
		out.State = "Yerel bütünlük OK"
		if metadata && !verified {
			out.State = "Checksum kaydı"
		}
		if out.Source {
			out.State = "Doğrulandı"
		} else {
			out.Note = "Kaynak checksum yok"
		}
		return out, nil
	} else if !os.IsNotExist(e) {
		return out, e
	}
	if !has {
		if _, e := os.Lstat(partPath); !os.IsNotExist(e) {
			return out, errors.New("Kaydı olmayan parça korunuyor, üzerine yazılmadı")
		}
		c = checkpoint{Source: source, Rel: rf.Rel, Size: rf.Size, ETag: rf.ETag, Expected: rf.Hashes}
		if e = saveCheckpoint(d, &c); e != nil {
			return out, e
		}
	}
	if st, e := os.Lstat(partPath); e == nil && !st.Mode().IsRegular() {
		return out, errors.New("Parça normal dosya değil")
	}
	f, e := os.OpenFile(partPath, os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return out, e
	}
	defer f.Close()
	if e = restorePrefix(ctx, f, &c, d); e != nil {
		return out, e
	}
	if c.offset() == rf.Size && !c.Complete && len(c.Blocks) > 0 {
		c.Blocks = c.Blocks[:len(c.Blocks)-1]
		if e = f.Truncate(c.offset()); e != nil {
			return out, e
		}
		if e = f.Sync(); e != nil {
			return out, e
		}
		if e = saveCheckpoint(d, &c); e != nil {
			return out, e
		}
		if _, e = f.Seek(c.offset(), io.SeekStart); e != nil {
			return out, e
		}
	}
	j.updateFile(rf.Rel, c.offset())
	for n := 0; n < 6; n++ {
		e = transfer(ctx, client, j, ep, rf, f, &c, d)
		if e == nil {
			break
		}
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		var transient retryErr
		if !errors.As(e, &transient) {
			return out, e
		}
		if !transient.rate {
			j.gate.problem()
			if e = sleep(ctx, time.Duration(1<<n)*time.Second); e != nil {
				return out, e
			}
		}
		if e = f.Truncate(c.offset()); e != nil {
			return out, e
		}
		if _, e = f.Seek(c.offset(), io.SeekStart); e != nil {
			return out, e
		}
		if n == 5 {
			return out, errors.New("Tekrar sınırı doldu; kayıtlı parça korundu")
		}
	}
	if c.offset() != rf.Size || !c.Complete {
		return out, errors.New("Eksik aktarım")
	}
	if e = f.Sync(); e != nil {
		return out, e
	}
	if e = f.Close(); e != nil {
		return out, e
	}
	out.Bytes = rf.Size
	out.State = "Doğrulanıyor"
	j.setFile(out)
	blocks := c.Blocks
	if rf.Size == 0 {
		blocks = []blockRecord{}
	}
	sha, verified, e := verifyFile(ctx, partPath, rf, blocks)
	if e != nil {
		return out, e
	}
	if _, e = os.Lstat(target); !os.IsNotExist(e) {
		return out, errors.New("Hedef doğrulama sırasında oluştu; üzerine yazılmadı")
	}
	// State directory is a sibling on the same target volume. Publish only after local verification.
	if e = publishNoReplace(partPath, target); e != nil {
		return out, e
	}
	out.SHA = sha
	out.Source = verified
	out.State = "Doğrulandı"
	if !out.Source {
		out.State = "Yerel bütünlük OK"
		out.Note = "Kaynak checksum yayımlanmamış"
		if metadata {
			out.State = "Checksum kaydı"
		}
	}
	return out, nil
}
func transferStateDir(root string) string {
	return filepath.Join(filepath.Dir(root), "_NGS_GO_STATE", digestString(strings.ToLower(root))[:24])
}

func runJob(ctx context.Context, j *job, s share, dest string) {
	defer j.cancel()
	go j.track(ctx)
	defer func() {
		if ctx.Err() != nil {
			j.mu.Lock()
			if j.state == "İndiriliyor" || j.state == "Taranıyor" {
				j.state = "Durduruldu"
				j.message = "Kayıtlı parçalar korundu"
			}
			j.mu.Unlock()
		}
	}()
	if !filepath.IsAbs(dest) {
		j.setState("Hata", "Mutlak hedef klasör gerekli")
		return
	}
	if e := os.MkdirAll(dest, 0700); e != nil {
		j.setState("Hata", "Hedef klasör oluşturulamadı")
		return
	}
	root, e := filepath.EvalSymlinks(dest)
	if e != nil {
		j.setState("Hata", "Hedef klasör açılamadı")
		return
	}
	state := transferStateDir(root)
	if e = os.MkdirAll(state, 0700); e != nil {
		j.setState("Hata", "İlerleme klasörü açılamadı")
		return
	}
	// Cross-process exclusivity for the selected data directory. A stale lock is intentionally not auto-deleted.
	lockPath := filepath.Join(state, "job.lock")
	lock, e := lockJob(lockPath)
	if e != nil {
		j.setState("Hata", "Bu hedefte başka bir indirici çalışıyor veya kayıt klasörü kilitlenemedi")
		return
	}
	defer lock.Close()
	source := digestString(s.origin + "/s/" + s.token)
	client := newDAVClient()
	defer client.CloseIdleConnections()
	ep, files, e := scan(ctx, client, j.gate, s)
	if e != nil {
		if ctx.Err() == nil {
			j.setState("Hata", e.Error())
		}
		return
	}
	for _, rf := range files {
		j.setFile(fileStatus{Rel: rf.Rel, Size: rf.Size, State: "Bekliyor"})
	}
	j.setState("İndiriliyor", "Önce kaynak checksum dosyaları alınıyor")
	byRel := map[string]int{}
	for i, rf := range files {
		byRel[strings.ToLower(rf.Rel)] = i
	}
	for _, rf := range files {
		rel, alg, isSidecar := sidecarInfo(rf.Rel)
		if !isSidecar {
			continue
		}
		i, ok := byRel[strings.ToLower(rel)]
		if !ok {
			continue
		}
		st, e := downloadOne(ctx, client, j, ep, rf, root, state, source, true)
		if e != nil {
			st.State = "Hata"
			st.Note = e.Error()
			j.setFile(st)
			if ctx.Err() == nil {
				j.setState("Hata", "Kaynak checksum dosyası alınamadı; veri aktarımı başlamadı")
			}
			return
		}
		j.setFile(st)
		p, e := safeTarget(root, rf.Rel)
		if e != nil {
			j.setState("Hata", "Checksum yolu geçersiz")
			return
		}
		v, e := parseSidecar(p, files[i].Rel, alg)
		if e == nil {
			e = addHash(files[i].Hashes, alg, v)
		}
		if e != nil {
			j.setState("Hata", "Kaynak checksum eşleşmedi veya çelişkili; veri aktarımı başlamadı")
			return
		}
	}
	j.setState("İndiriliyor", "Gerçek veri akışı; doğruluk kontrolü etkin")
	// Schedule large files first, so a pool is less likely to finish with one slow
	// remaining BAM. Sidecars have already been fetched and validated above.
	sort.SliceStable(files, func(i, k int) bool { return files[i].Size > files[k].Size })
	queue := make(chan remoteFile)
	var workers sync.WaitGroup
	for w := 0; w < 4; w++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for rf := range queue {
				if ctx.Err() != nil {
					return
				}
				st, e := downloadOne(ctx, client, j, ep, rf, root, state, source, false)
				if e != nil {
					st.State = "Hata"
					st.Note = e.Error()
					if ctx.Err() != nil {
						st.State = "Durduruldu"
					}
				}
				j.setFile(st)
			}
		}()
	}
outer:
	for _, rf := range files {
		if rel, _, side := sidecarInfo(rf.Rel); side {
			if _, ok := byRel[strings.ToLower(rel)]; ok {
				continue
			}
		}
		select {
		case queue <- rf:
		case <-ctx.Done():
			break outer
		}
	}
	close(queue)
	workers.Wait()
	if ctx.Err() != nil {
		return
	}
	v := j.snapshot()
	bad, unknown := 0, 0
	for _, f := range v.Files {
		if f.State == "Hata" || f.Bytes != f.Size || f.SHA == "" {
			bad++
		} else if !f.Source && f.State != "Checksum kaydı" {
			unknown++
		}
	}
	if bad > 0 {
		j.setState("Hata", fmt.Sprintf("%d dosya tamamlanmadı; parçalar korundu", bad))
	} else if unknown > 0 {
		j.setState("Kontrol gerekli", fmt.Sprintf("%d dosyada kaynak checksum yok; yerel SHA-256 var, tam doğrulandı sayılmadı", unknown))
	} else {
		j.setState("Tam doğrulandı", "Tüm dosyaların kaynak ve disk bütünlüğü denetlendi")
	}
}
