package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testJob() *job { return &job{gate: newLimiter(2), files: map[string]fileStatus{}} }
func makeRF(url, rel string, data []byte) remoteFile {
	return remoteFile{URL: url, Rel: rel, Size: int64(len(data)), ETag: "\"version1\"", Hashes: map[string]string{"sha256": digestString(string(data))}}
}
func TestDownloadAndExisting(t *testing.T) {
	data := []byte("synthetic NGS test payload")
	var gets atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gets.Add(1)
		w.Header().Set("ETag", "\"version1\"")
		w.Write(data)
	}))
	defer srv.Close()
	root, state := t.TempDir(), t.TempDir()
	rf := makeRF(srv.URL, "sample.bin", data)
	for i := 0; i < 2; i++ {
		st, e := downloadOne(context.Background(), srv.Client(), testJob(), endpoint{}, rf, root, state, "test-source", false)
		if e != nil || !st.Source || st.SHA != rf.Hashes["sha256"] {
			t.Fatalf("%+v %v", st, e)
		}
	}
	if gets.Load() != 1 {
		t.Fatalf("expected one download, got %d", gets.Load())
	}
	got, e := os.ReadFile(filepath.Join(root, rf.Rel))
	if e != nil || !bytes.Equal(data, got) {
		t.Fatal("data mismatch")
	}
}
func TestWrongChecksumNeverPublished(t *testing.T) {
	data := []byte("wrong bytes")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(data) }))
	defer srv.Close()
	root, state := t.TempDir(), t.TempDir()
	rf := makeRF(srv.URL, "bad.bin", data)
	rf.Hashes["sha256"] = digestString("different")
	_, e := downloadOne(context.Background(), srv.Client(), testJob(), endpoint{}, rf, root, state, "s", false)
	if e == nil || !strings.Contains(e.Error(), "checksum") {
		t.Fatalf("wrong result: %v", e)
	}
	if _, e = os.Stat(filepath.Join(root, rf.Rel)); !os.IsNotExist(e) {
		t.Fatal("bad file published")
	}
}
func TestExistingMismatchNeverOverwritten(t *testing.T) {
	root, state := t.TempDir(), t.TempDir()
	rf := makeRF("http://invalid", "data.bin", []byte("correct"))
	p := filepath.Join(root, rf.Rel)
	os.WriteFile(p, []byte("corrupt"), 0600)
	_, e := downloadOne(context.Background(), http.DefaultClient, testJob(), endpoint{}, rf, root, state, "s", false)
	if e == nil {
		t.Fatal("expected error")
	}
	got, _ := os.ReadFile(p)
	if string(got) != "corrupt" {
		t.Fatal("overwritten")
	}
}
func TestUnknownSourceNotVerified(t *testing.T) {
	data := []byte("no upstream hash")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(data) }))
	defer srv.Close()
	rf := makeRF(srv.URL, "data.bin", data)
	rf.Hashes = nil
	st, e := downloadOne(context.Background(), srv.Client(), testJob(), endpoint{}, rf, t.TempDir(), t.TempDir(), "s", false)
	if e != nil || st.Source || st.SHA == "" {
		t.Fatalf("%+v %v", st, e)
	}
}
func TestResumeRangeAndCorruptPrefix(t *testing.T) {
	data := bytes.Repeat([]byte{0x42}, int(blockSize+1024))
	root, state := t.TempDir(), t.TempDir()
	var received atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != fmt.Sprintf("bytes=%d-", blockSize) || r.Header.Get("If-Range") != "\"version1\"" {
			t.Error("bad range/validator")
			w.WriteHeader(400)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", blockSize, len(data)-1, len(data)))
		w.Header().Set("Content-Length", "1024")
		w.Header().Set("ETag", "\"version1\"")
		w.WriteHeader(206)
		n, _ := w.Write(data[blockSize:])
		received.Add(int64(n))
	}))
	defer srv.Close()
	rf := makeRF(srv.URL, "big.bin", data)
	d := filepath.Join(state, digestString(rf.Rel))
	os.MkdirAll(d, 0700)
	cp := checkpoint{Source: "s", Rel: rf.Rel, Size: rf.Size, ETag: rf.ETag, Expected: rf.Hashes, Blocks: []blockRecord{{blockSize, digestString(string(data[:blockSize]))}}}
	if e := saveCheckpoint(d, &cp); e != nil {
		t.Fatal(e)
	}
	part := filepath.Join(d, "payload.part")
	if e := os.WriteFile(part, append(data[:blockSize:blockSize], []byte("uncommitted")...), 0600); e != nil {
		t.Fatal(e)
	}
	st, e := downloadOne(context.Background(), srv.Client(), testJob(), endpoint{}, rf, root, state, "s", false)
	if e != nil || !st.Source || received.Load() != 1024 {
		t.Fatalf("%+v %v received=%d", st, e, received.Load())
	}
	f, e := os.OpenFile(part, os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	f.Truncate(blockSize)
	f.WriteAt([]byte("corruption"), 0)
	cp.Complete = false
	if e = restorePrefix(context.Background(), f, &cp, d); e != nil || cp.offset() != 0 {
		t.Fatalf("corrupt prefix retained: %d %v", cp.offset(), e)
	}
}
func TestRangeAndRateSafety(t *testing.T) {
	r := &http.Response{StatusCode: 206, ContentLength: 5, Header: http.Header{"Content-Range": []string{"bytes 4-9/10"}}}
	if verifyRange(r, 5, 10) == nil {
		t.Fatal("incorrect range accepted")
	}
	r.StatusCode = 200
	if verifyRange(r, 5, 10) == nil {
		t.Fatal("resumed 200 accepted")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "1200")
		w.WriteHeader(429)
	}))
	defer srv.Close()
	j := testJob()
	rf := makeRF(srv.URL, "test.bin", []byte("abc"))
	dir := t.TempDir()
	f, _ := os.Create(filepath.Join(dir, "part"))
	defer f.Close()
	cp := checkpoint{}
	e := transfer(context.Background(), srv.Client(), j, endpoint{}, rf, f, &cp, dir)
	if e == nil {
		t.Fatal("expected HTTP429")
	}
	j.gate.set(4)
	_, limit, until := j.gate.state()
	if limit != 1 || until < time.Now().Add(19*time.Minute).Unix() {
		t.Fatal("rate protection not honored")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if j.gate.acquire(ctx) == nil {
		t.Fatal("cooldown bypassed")
	}
}
func TestGzipCRC(t *testing.T) {
	var b bytes.Buffer
	g := gzip.NewWriter(&b)
	io.WriteString(g, "synthetic reads")
	g.Close()
	data := b.Bytes()
	rf := makeRF("", "reads.fastq.gz", data)
	p := filepath.Join(t.TempDir(), "reads.fastq.gz")
	os.WriteFile(p, data, 0600)
	if _, ok, e := verifyFile(context.Background(), p, rf, nil); e != nil || !ok {
		t.Fatalf("valid gzip: %v", e)
	}
	data[len(data)-8] ^= 0xff
	os.WriteFile(p, data, 0600)
	rf.Hashes = nil
	if _, _, e := verifyFile(context.Background(), p, rf, nil); e == nil {
		t.Fatal("corrupt CRC accepted")
	}
}
func TestInputGuardsAndVersions(t *testing.T) {
	for _, p := range []string{"../escape", "a/../b", "NUL.txt", "a\\b", "foo:bar", "a/."} {
		if validRel(p) == nil {
			t.Errorf("accepted %q", p)
		}
	}
	if _, e := parseShare("https://example.com/s/test", ""); e == nil {
		t.Fatal("other origin accepted")
	}
	if _, e := parseShare("https://genclouddrive.com/index.php/s/test", ""); e != nil {
		t.Fatal(e)
	}
	if !newer("0.2.0", "0.1.0") || newer("0.1.0", "0.2.0") || newer("0.1.0-preview", "0.1.0") {
		t.Fatal("version ordering")
	}
	a := newApp("127.0.0.1:12345")
	req := httptest.NewRequest("GET", "http://127.0.0.1:12345/api/status", nil)
	w := httptest.NewRecorder()
	a.ServeHTTP(w, req)
	if w.Code != 403 {
		t.Fatal("unauthorized status")
	}
	req = httptest.NewRequest("GET", "http://127.0.0.1:12345/", nil)
	w = httptest.NewRecorder()
	a.ServeHTTP(w, req)
	if w.Code != 200 || !strings.Contains(w.Body.String(), a.token) {
		t.Fatal("panel unavailable")
	}
}

func TestFolderSelectionAuthenticationAndCancellation(t *testing.T) {
	a := newApp("127.0.0.1:12345")
	selected := t.TempDir()
	calls := 0
	a.pickFolder = func(ctx context.Context, initial string) (string, error) {
		calls++
		if initial != selected {
			t.Errorf("initial path not passed")
		}
		if calls == 2 {
			return "", nil
		}
		return selected, nil
	}
	request := func(auth bool) *httptest.ResponseRecorder {
		data, _ := json.Marshal(map[string]string{"initial": selected})
		req := httptest.NewRequest("POST", a.origin+"/api/folder", bytes.NewReader(data))
		req.Header.Set("Origin", a.origin)
		req.Header.Set("Content-Type", "application/json")
		if auth {
			req.Header.Set("X-NGS-Token", a.token)
		}
		w := httptest.NewRecorder()
		a.ServeHTTP(w, req)
		return w
	}
	if w := request(false); w.Code != 403 || calls != 0 {
		t.Fatal("unauthorized folder selection")
	}
	w := request(true)
	var got map[string]string
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || got["path"] != selected {
		t.Fatalf("folder selection response: %s", w.Body.String())
	}
	w = request(true)
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || got["path"] != "" {
		t.Fatal("cancel not preserved")
	}
	a.picking.Store(true)
	if w := request(true); w.Code != 409 || calls != 2 {
		t.Fatal("duplicate dialog allowed")
	}
}

func TestBufferedTransferMultiBlock(t *testing.T) {
	data := bytes.Repeat([]byte{0x42}, int(blockSize+777777))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		for off := 0; off < len(data); {
			end := min(off+16384, len(data))
			if _, e := w.Write(data[off:end]); e != nil {
				return
			}
			off = end
		}
	}))
	defer srv.Close()
	rf := makeRF(srv.URL, "buffered.bin", data)
	root, state := t.TempDir(), t.TempDir()
	j := testJob()
	st, e := downloadOne(context.Background(), srv.Client(), j, endpoint{}, rf, root, state, "test", false)
	if e != nil || !st.Source || j.netBytes.Load() != int64(len(data)) {
		t.Fatalf("buffered download: %+v %v, counted=%d", st, e, j.netBytes.Load())
	}
	cp, ok, e := loadCheckpoint(filepath.Join(state, digestString(rf.Rel)))
	if e != nil || !ok || !cp.Complete || len(cp.Blocks) != 2 || cp.Blocks[0].Size != blockSize || cp.Blocks[1].Size != 777777 {
		t.Fatal("checkpoint compatibility lost")
	}
}
