package main

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const blockSize int64 = 64 << 20

func hashLength(a string) int {
	switch a {
	case "md5":
		return 32
	case "sha1":
		return 40
	case "sha256":
		return 64
	}
	return 0
}
func addHash(m map[string]string, a, v string) error {
	v = strings.ToLower(strings.TrimSpace(v))
	if len(v) != hashLength(a) || hashLength(a) == 0 {
		return errors.New("Kaynak checksum biçimi geçersiz")
	}
	if _, e := hex.DecodeString(v); e != nil {
		return errors.New("Kaynak checksum HEX değil")
	}
	if old, ok := m[a]; ok && old != v {
		return errors.New("Kaynak checksum değerleri çelişiyor")
	}
	m[a] = v
	return nil
}
func digestString(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
func validRel(rel string) error {
	if rel == "" || len(rel) > 1024 || strings.Contains(rel, "\\") {
		return errors.New("Geçersiz dosya yolu")
	}
	for _, p := range strings.Split(rel, "/") {
		if p == "" || p == "." || p == ".." || strings.TrimRight(p, " .") != p || strings.ContainsAny(p, "<>:\"|?*") {
			return errors.New("Windows ile uyumsuz dosya adı")
		}
		for _, r := range p {
			if r < 32 || r == 127 {
				return errors.New("Dosya adında kontrol karakteri")
			}
		}
		head := strings.ToUpper(strings.Split(p, ".")[0])
		if head == "CON" || head == "PRN" || head == "AUX" || head == "NUL" || regexp.MustCompile(`^(COM|LPT)[1-9]$`).MatchString(head) {
			return errors.New("Ayrılmış Windows dosya adı")
		}
	}
	return nil
}
func safeTarget(root, rel string) (string, error) {
	if e := validRel(rel); e != nil {
		return "", e
	}
	current := root
	parts := strings.Split(rel, "/")
	for i, p := range parts {
		current = filepath.Join(current, p)
		st, e := os.Lstat(current)
		if e == nil {
			if st.Mode()&os.ModeSymlink != 0 {
				return "", errors.New("Sembolik bağlantı reddedildi")
			}
			if i < len(parts)-1 && !st.IsDir() {
				return "", errors.New("Dizin yolu geçersiz")
			}
			if i == len(parts)-1 && !st.Mode().IsRegular() {
				return "", errors.New("Normal dosya değil")
			}
		} else if !os.IsNotExist(e) {
			return "", e
		} else if i < len(parts)-1 {
			if e = os.Mkdir(current, 0700); e != nil && !os.IsExist(e) {
				return "", e
			}
		}
	}
	return current, nil
}

type blockRecord struct {
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}
type checkpoint struct {
	Seq      int64             `json:"seq"`
	Source   string            `json:"source"`
	Rel      string            `json:"rel"`
	Size     int64             `json:"size"`
	ETag     string            `json:"etag"`
	Expected map[string]string `json:"expected"`
	Blocks   []blockRecord     `json:"blocks"`
	Complete bool              `json:"complete"`
}

func (c checkpoint) offset() int64 {
	var n int64
	for _, b := range c.Blocks {
		n += b.Size
	}
	return n
}
func loadCheckpoint(dir string) (checkpoint, bool, error) {
	var best checkpoint
	found := false
	present := false
	for i := 0; i < 2; i++ {
		p := filepath.Join(dir, fmt.Sprintf("checkpoint-%d.json", i))
		b, e := os.ReadFile(p)
		if os.IsNotExist(e) {
			continue
		}
		if e != nil {
			return best, false, e
		}
		present = true
		var c checkpoint
		if json.Unmarshal(b, &c) != nil || c.Seq < 1 || c.Size < 0 || c.Source == "" || c.Rel == "" {
			continue
		}
		var total int64
		valid := true
		for j, v := range c.Blocks {
			if v.Size <= 0 || v.Size > blockSize || len(v.SHA256) != 64 || v.Size > c.Size-total || j < len(c.Blocks)-1 && v.Size != blockSize {
				valid = false
				break
			}
			if _, e := hex.DecodeString(v.SHA256); e != nil {
				valid = false
				break
			}
			total += v.Size
		}
		if !valid {
			continue
		}
		if !found || c.Seq > best.Seq {
			best = c
			found = true
		}
	}
	if present && !found {
		return best, false, errors.New("Checkpoint hasarlı; eldeki parça korunuyor")
	}
	return best, found, nil
}

// Alternating file slots: the other intact checkpoint remains if rename is interrupted.
func saveCheckpoint(dir string, c *checkpoint) error {
	c.Seq++
	data, e := json.Marshal(c)
	if e != nil {
		return e
	}
	p := filepath.Join(dir, fmt.Sprintf("checkpoint-%d.json", c.Seq%2))
	tmp, e := os.CreateTemp(dir, "checkpoint-temp-")
	if e != nil {
		return e
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, e = tmp.Write(data); e == nil {
		e = tmp.Sync()
	}
	ce := tmp.Close()
	if e == nil {
		e = ce
	}
	if e != nil {
		return e
	}
	if e = os.Remove(p); e != nil && !os.IsNotExist(e) {
		return e
	}
	return os.Rename(name, p)
}
func checkpointMatches(c checkpoint, source string, f remoteFile) bool {
	if c.Source != source || c.Rel != f.Rel || c.Size != f.Size || c.ETag != f.ETag || len(c.Expected) != len(f.Hashes) {
		return false
	}
	for k, v := range c.Expected {
		if f.Hashes[k] != v {
			return false
		}
	}
	return true
}
func strongETag(v string) bool {
	return len(v) >= 2 && strings.HasPrefix(v, "\"") && strings.HasSuffix(v, "\"")
}
func restorePrefix(ctx context.Context, f *os.File, c *checkpoint, dir string) error {
	// Re-read each recorded block from disk after interruption. Never trust length alone.
	if _, e := f.Seek(0, io.SeekStart); e != nil {
		return e
	}
	var offset int64
	good := 0
	for _, b := range c.Blocks {
		if e := ctx.Err(); e != nil {
			return e
		}
		h := sha256.New()
		n, e := io.CopyN(h, f, b.Size)
		if e != nil || n != b.Size || hex.EncodeToString(h.Sum(nil)) != b.SHA256 {
			break
		}
		offset += b.Size
		good++
	}
	st, e := f.Stat()
	if e != nil {
		return e
	}
	if st.Size() != offset {
		if e = f.Truncate(offset); e != nil {
			return e
		}
		if e = f.Sync(); e != nil {
			return e
		}
	}
	if good != len(c.Blocks) {
		c.Blocks = c.Blocks[:good]
		c.Complete = false
		if e = saveCheckpoint(dir, c); e != nil {
			return e
		}
	}
	_, e = f.Seek(offset, io.SeekStart)
	return e
}

type observedReader struct {
	r       io.Reader
	ctx     context.Context
	hs      map[string]hash.Hash
	blocks  []blockRecord
	bi      int
	bh      hash.Hash
	bn      int64
	n       int64
	invalid bool
}

func (o *observedReader) Read(p []byte) (int, error) {
	if e := o.ctx.Err(); e != nil {
		return 0, e
	}
	n, e := o.r.Read(p)
	if n > 0 {
		o.n += int64(n)
		d := p[:n]
		for _, h := range o.hs {
			h.Write(d)
		}
		if o.blocks != nil {
			for len(d) > 0 {
				if o.bi >= len(o.blocks) {
					o.invalid = true
					break
				}
				if o.bh == nil {
					o.bh = sha256.New()
				}
				left := o.blocks[o.bi].Size - o.bn
				m := len(d)
				if int64(m) > left {
					m = int(left)
				}
				o.bh.Write(d[:m])
				o.bn += int64(m)
				d = d[m:]
				if o.bn == o.blocks[o.bi].Size {
					if hex.EncodeToString(o.bh.Sum(nil)) != o.blocks[o.bi].SHA256 {
						o.invalid = true
					}
					o.bi++
					o.bn = 0
					o.bh = nil
				}
			}
		}
	}
	return n, e
}
func isGzip(rel string) bool {
	v := strings.ToLower(rel)
	return strings.HasSuffix(v, ".gz") || strings.HasSuffix(v, ".bam")
}
func verifyFile(ctx context.Context, name string, rf remoteFile, blocks []blockRecord) (string, bool, error) {
	f, e := os.Open(name)
	if e != nil {
		return "", false, e
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil || !st.Mode().IsRegular() || st.Size() != rf.Size {
		return "", false, errors.New("Yerel dosya boyutu uyuşmuyor")
	}
	hs := map[string]hash.Hash{"sha256": sha256.New()}
	if _, ok := rf.Hashes["md5"]; ok {
		hs["md5"] = md5.New()
	}
	if _, ok := rf.Hashes["sha1"]; ok {
		hs["sha1"] = sha1.New()
	}
	o := &observedReader{r: f, ctx: ctx, hs: hs, blocks: blocks}
	if isGzip(rf.Rel) {
		if st.Size() == 0 {
			return "", false, errors.New("Boş GZIP/BAM dosyası")
		}
		br := bufio.NewReaderSize(o, 256<<10)
		gz, e := gzip.NewReader(br)
		if e != nil {
			return "", false, errors.New("GZIP/BGZF başlığı geçersiz")
		}
		_, e = io.Copy(io.Discard, gz)
		ce := gz.Close()
		if e != nil || ce != nil {
			return "", false, errors.New("GZIP/BGZF CRC veya sıkıştırma bütünlüğü hatalı")
		}
		if _, e = io.Copy(io.Discard, br); e != nil {
			return "", false, e
		}
	} else {
		if _, e = io.Copy(io.Discard, o); e != nil {
			return "", false, e
		}
	}
	if o.n != rf.Size || o.invalid || blocks != nil && (o.bi != len(blocks) || o.bn != 0) {
		return "", false, errors.New("Disk verisi aktarım/checkpoint kaydıyla uyuşmuyor")
	}
	after, e := os.Stat(name)
	if e != nil || !os.SameFile(st, after) || after.Size() != st.Size() || !after.ModTime().Equal(st.ModTime()) {
		return "", false, errors.New("Doğrulama sırasında dosya değişti")
	}
	if e := ctx.Err(); e != nil {
		return "", false, e
	}
	for a, v := range rf.Hashes {
		h, ok := hs[a]
		if !ok || hex.EncodeToString(h.Sum(nil)) != v {
			return "", false, fmt.Errorf("Kaynak %s checksum uyuşmuyor", a)
		}
	}
	return hex.EncodeToString(hs["sha256"].Sum(nil)), len(rf.Hashes) > 0, nil
}
func sidecarInfo(rel string) (string, string, bool) {
	l := strings.ToLower(rel)
	for _, x := range []struct{ suffix, alg string }{{".md5sum", "md5"}, {".sha256sum", "sha256"}, {".sha1sum", "sha1"}, {".md5", "md5"}, {".sha256", "sha256"}, {".sha1", "sha1"}} {
		if strings.HasSuffix(l, x.suffix) {
			return rel[:len(rel)-len(x.suffix)], x.alg, true
		}
	}
	return "", "", false
}
func parseSidecar(p, rel, alg string) (string, error) {
	f, e := os.Open(p)
	if e != nil {
		return "", e
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil || st.Size() > 1<<20 {
		return "", errors.New("Checksum yan dosyası okunamadı veya 1 MiB sınırını aşıyor")
	}
	s := bufio.NewScanner(io.LimitReader(f, 1<<20))
	s.Buffer(make([]byte, 4096), 1<<20)
	want := filepath.Base(filepath.FromSlash(rel))
	var result string
	for s.Scan() {
		line := strings.TrimSpace(s.Text())
		if line == "" {
			continue
		}
		// GNU checksum or digest-only sidecar; absolute vendor paths matched only by exact basename.
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		v := strings.ToLower(fields[0])
		if len(v) != hashLength(alg) {
			continue
		}
		if _, e := hex.DecodeString(v); e != nil {
			continue
		}
		if len(fields) > 1 {
			name := strings.TrimSpace(line[len(fields[0]):])
			name = strings.TrimPrefix(name, "*")
			name = strings.ReplaceAll(name, "\\", "/")
			if filepath.Base(filepath.FromSlash(name)) != want {
				continue
			}
		}
		if result != "" && result != v {
			return "", errors.New("Checksum yan dosyasında çelişki")
		}
		result = v
	}
	if e := s.Err(); e != nil {
		return "", e
	}
	if result == "" {
		return "", errors.New("Kaynak checksum yan dosyası eşleştirilemedi")
	}
	return result, nil
}
