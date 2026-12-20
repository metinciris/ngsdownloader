package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/md5"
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

func TestExistingSidecarAndFastqFromOtherDownloader(t *testing.T) {
	root, state := t.TempDir(), t.TempDir()
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte("@synthetic\nACGT\n+\n!!!!\n"))
	if e := zw.Close(); e != nil {
		t.Fatal(e)
	}
	reads := gz.Bytes()
	md5sum := fmt.Sprintf("%x", md5.Sum(reads))
	rel := "synthetic_1.fq.gz"
	sidecar := []byte(md5sum + "  /vendor/export/" + rel + "\n")
	report := []byte("<html>synthetic report</html>")
	for name, data := range map[string][]byte{rel: reads, rel + ".md5sum": sidecar, "report.html": report} {
		if e := os.WriteFile(filepath.Join(root, name), data, 0600); e != nil {
			t.Fatal(e)
		}
	}
	var sideGets, dataGets, reportGets atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", "\"version1\"")
		switch r.URL.Path {
		case "/side":
			sideGets.Add(1)
			_, _ = w.Write(sidecar)
		case "/data":
			dataGets.Add(1)
			_, _ = w.Write(reads)
		case "/report":
			reportGets.Add(1)
			_, _ = w.Write(report)
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	j := testJob()
	src := "synthetic-source"
	sc := makeRF(srv.URL+"/side", rel+".md5sum", sidecar)
	sc.Hashes = nil
	st, e := downloadOne(context.Background(), srv.Client(), j, endpoint{}, sc, root, state, src, true)
	if e != nil || !st.Source || sideGets.Load() != 1 {
		t.Fatalf("existing checksum: %+v %v", st, e)
	}
	v, e := parseSidecar(filepath.Join(root, sc.Rel), rel, "md5")
	if e != nil || v != md5sum {
		t.Fatalf("checksum parse: %s %v", v, e)
	}
	rf := makeRF(srv.URL+"/data", rel, reads)
	rf.Hashes = map[string]string{"md5": v}
	st, e = downloadOne(context.Background(), srv.Client(), j, endpoint{}, rf, root, state, src, false)
	if e != nil || !st.Source || dataGets.Load() != 0 {
		t.Fatalf("existing reads were downloaded or not verified: %+v %v", st, e)
	}
	rep := makeRF(srv.URL+"/report", "report.html", report)
	rep.Hashes = nil
	st, e = downloadOne(context.Background(), srv.Client(), j, endpoint{}, rep, root, state, src, false)
	if e != nil || !st.Source || reportGets.Load() != 1 {
		t.Fatalf("existing report: %+v %v", st, e)
	}
	for name, expected := range map[string][]byte{rel: reads, rel + ".md5sum": sidecar, "report.html": report} {
		got, e := os.ReadFile(filepath.Join(root, name))
		if e != nil || !bytes.Equal(got, expected) {
			t.Fatalf("existing file modified: %s", name)
		}
	}
}

func TestExistingSidecarMismatchPreserved(t *testing.T) {
	root, state := t.TempDir(), t.TempDir()
	remote := []byte("0123456789abcdef0123456789abcdef  sample.gz\n")
	local := []byte("0123456789abcdef0123456789abcde0  sample.gz\n")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(remote) }))
	defer srv.Close()
	rf := makeRF(srv.URL, "sample.gz.md5sum", remote)
	rf.Hashes = nil
	target := filepath.Join(root, rf.Rel)
	if e := os.WriteFile(target, local, 0600); e != nil {
		t.Fatal(e)
	}
	st, e := downloadOne(context.Background(), srv.Client(), testJob(), endpoint{}, rf, root, state, "s", true)
	if e == nil || st.Source {
		t.Fatal("mismatched local checksum accepted")
	}
	got, e := os.ReadFile(target)
	if e != nil || !bytes.Equal(got, local) {
		t.Fatal("mismatched file was overwritten")
	}
}

func TestUnknownLargeAndCompressedFilesNeverRedownloaded(t *testing.T) {
	root, state := t.TempDir(), t.TempDir()
	var gets atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { gets.Add(1); w.WriteHeader(500) }))
	defer srv.Close()
	for _, rf := range []remoteFile{
		{Rel: "large.txt", URL: srv.URL, Size: smallReferenceLimit + 1},
		{Rel: "reads.fq.gz", URL: srv.URL, Size: 1024},
	} {
		f, e := os.Create(filepath.Join(root, rf.Rel))
		if e != nil {
			t.Fatal(e)
		}
		if e = f.Truncate(rf.Size); e != nil {
			t.Fatal(e)
		}
		f.Close()
		if _, e = downloadOne(context.Background(), srv.Client(), testJob(), endpoint{}, rf, root, state, "s", false); e == nil {
			t.Fatal("unverified file accepted")
		}
	}
	if gets.Load() != 0 {
		t.Fatal("unverified large/compressed file fetched again")
	}
}

func TestSmallComparisonRateLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "1200")
		w.WriteHeader(429)
	}))
	defer srv.Close()
	j := testJob()
	rf := makeRF(srv.URL, "small.md5sum", []byte("synthetic"))
	if _, e := readSmallReference(context.Background(), srv.Client(), j, endpoint{}, rf); e == nil {
		t.Fatal("expected server protection")
	}
	_, limit, until := j.gate.state()
	if limit != 1 || until < time.Now().Add(19*time.Minute).Unix() {
		t.Fatal("small comparison did not honor cooldown")
	}
}

func TestDestinationConfirmationRequired(t *testing.T) {
	base := t.TempDir()
	for _, tc := range []struct {
		name                  string
		files, state, missing bool
	}{
		{"empty", false, false, false},
		{"existing", true, false, false},
		{"state-only", false, true, false},
		{"both", true, true, false},
		{"new", false, false, true},
		{"deleted-target-state", false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dest := filepath.Join(base, tc.name)
			if !tc.missing {
				if e := os.MkdirAll(dest, 0700); e != nil {
					t.Fatal(e)
				}
			}
			if tc.files {
				if e := os.WriteFile(filepath.Join(dest, "synthetic.txt"), []byte("preserve"), 0600); e != nil {
					t.Fatal(e)
				}
			}
			if tc.state {
				if e := os.MkdirAll(transferStateDir(dest), 0700); e != nil {
					t.Fatal(e)
				}
				if e := os.WriteFile(filepath.Join(transferStateDir(dest), "record"), []byte("synthetic"), 0600); e != nil {
					t.Fatal(e)
				}
			}
			// The test overrides the remote job so no real network request is ever made.
			a := newApp("127.0.0.1:12345")
			started := make(chan string, 2)
			a.run = func(ctx context.Context, j *job, s share, dir string) {
				started <- dir
				j.setState("Tamamlandı", "synthetic")
				j.cancel()
			}
			send := func(confirm bool) map[string]bool {
				b, _ := json.Marshal(map[string]any{"share": "https://genclouddrive.com/index.php/s/synthetic", "dest": dest, "mode": 0, "confirm_existing": confirm})
				req := httptest.NewRequest("POST", a.origin+"/api/start", bytes.NewReader(b))
				req.Header.Set("Origin", a.origin)
				req.Header.Set("X-NGS-Token", a.token)
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				a.ServeHTTP(w, req)
				var result map[string]bool
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil {
					t.Fatalf("start response: %d %s", w.Code, w.Body.String())
				}
				return result
			}
			r := send(false)
			if tc.files || tc.state {
				if r["ok"] || !r["confirmation_required"] || r["existing_files"] != tc.files || r["previous_state"] != tc.state {
					t.Fatalf("incorrect prompt: %+v", r)
				}
				if a.current != nil {
					t.Fatal("job started without confirmation")
				}
				select {
				case <-started:
					t.Fatal("runner called without confirmation")
				default:
				}
				r = send(true)
			}
			if !r["ok"] {
				t.Fatalf("job not accepted: %+v", r)
			}
			select {
			case got := <-started:
				if got != dest {
					t.Fatal("wrong destination")
				}
			case <-time.After(time.Second):
				t.Fatal("runner not called")
			}
			if tc.files {
				data, e := os.ReadFile(filepath.Join(dest, "synthetic.txt"))
				if e != nil || string(data) != "preserve" {
					t.Fatal("existing file was modified")
				}
			}
		})
	}
}

func TestDestinationRejectsFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "not-a-folder")
	if e := os.WriteFile(p, []byte("x"), 0600); e != nil {
		t.Fatal(e)
	}
	if _, _, e := destinationStatus(p); e == nil {
		t.Fatal("file accepted as destination")
	}
}
