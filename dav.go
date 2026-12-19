package main

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
)

type remoteFile struct {
	Rel    string
	URL    string
	Size   int64
	ETag   string
	Hashes map[string]string
}
type share struct{ origin, token, password string }
type davProp struct {
	Resource struct {
		Collection *struct{} `xml:"collection"`
	} `xml:"resourcetype"`
	Size      string `xml:"getcontentlength"`
	ETag      string `xml:"getetag"`
	Checksums struct {
		Items []string `xml:"checksum"`
		Text  string   `xml:",chardata"`
	} `xml:"checksums"`
}
type davResponse struct {
	Href  string `xml:"href"`
	Props []struct {
		Status string  `xml:"status"`
		Prop   davProp `xml:"prop"`
	} `xml:"propstat"`
}
type davList struct {
	Responses []davResponse `xml:"response"`
}

func parseShare(raw, pwd string) (share, error) {
	u, e := url.Parse(strings.TrimSpace(raw))
	if e != nil || u.Scheme != "https" || u.Host != "genclouddrive.com" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return share{}, errors.New("Yalnız https://genclouddrive.com/index.php/s/... paylaşım bağlantısı desteklenir.")
	}
	p := strings.Trim(u.Path, "/")
	p = strings.TrimPrefix(p, "index.php/")
	a := strings.Split(p, "/")
	if len(a) != 2 || a[0] != "s" || a[1] == "" || len(a[1]) > 256 {
		return share{}, errors.New("Paylaşım bağlantısı biçimi geçersiz")
	}
	for _, r := range a[1] {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return share{}, errors.New("Paylaşım kodu geçersiz")
		}
	}
	return share{"https://genclouddrive.com", a[1], pwd}, nil
}

type endpoint struct{ root, user, password string }

func (s share) endpoints() []endpoint {
	root := s.origin + "/public.php/dav/files/" + url.PathEscape(s.token) + "/"
	if s.password != "" {
		return []endpoint{{root, "anonymous", s.password}, {s.origin + "/public.php/webdav/", s.token, s.password}}
	}
	return []endpoint{{root, "", ""}, {s.origin + "/public.php/webdav/", s.token, ""}}
}
func newDAVClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DisableCompression = true
	tr.MaxConnsPerHost = 4
	tr.MaxIdleConnsPerHost = 4
	tr.ResponseHeaderTimeout = 60 * time.Second
	// No credential propagation or share-token leakage to other origins.
	return &http.Client{Transport: tr, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > 4 || req.URL.Scheme != via[0].URL.Scheme || req.URL.Host != via[0].URL.Host {
			return errors.New("Dış sunucuya yönlendirme reddedildi")
		}
		return nil
	}}
}
func request(ctx context.Context, method, address string, ep endpoint, body io.Reader) (*http.Request, error) {
	r, e := http.NewRequestWithContext(ctx, method, address, body)
	if e != nil {
		return nil, e
	}
	r.Header.Set("Accept-Encoding", "identity")
	r.Header.Set("User-Agent", "NGS Downloader Web/"+version)
	if ep.user != "" {
		r.SetBasicAuth(ep.user, ep.password)
	}
	return r, nil
}

const propXML = `<?xml version="1.0"?><d:propfind xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns"><d:prop><d:resourcetype/><d:getcontentlength/><d:getetag/><oc:checksums/></d:prop></d:propfind>`

func propfind(ctx context.Context, client *http.Client, gate *limiter, ep endpoint, address string) (davList, int, error) {
	for attempt := 0; attempt < 4; attempt++ {
		if e := gate.wait(ctx); e != nil {
			return davList{}, 0, e
		}
		cctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		r, e := request(cctx, "PROPFIND", address, ep, strings.NewReader(propXML))
		if e != nil {
			cancel()
			return davList{}, 0, e
		}
		r.Header.Set("Depth", "1")
		r.Header.Set("Content-Type", "application/xml")
		resp, e := client.Do(r)
		if e != nil {
			cancel()
			if ctx.Err() != nil {
				return davList{}, 0, ctx.Err()
			}
			return davList{}, 0, errors.New("WebDAV bağlantı hatası")
		}
		status := resp.StatusCode
		if status == 429 || status == 503 {
			gate.block(retryAfter(resp.Header.Get("Retry-After")))
			resp.Body.Close()
			cancel()
			continue
		}
		if status != 207 {
			resp.Body.Close()
			cancel()
			return davList{}, status, fmt.Errorf("WebDAV HTTP %d", status)
		}
		var d davList
		raw, e := io.ReadAll(io.LimitReader(resp.Body, 32<<20+1))
		resp.Body.Close()
		cancel()
		if e != nil || len(raw) > 32<<20 {
			return d, status, errors.New("WebDAV dosya listesi okunamadı veya çok büyük")
		}
		e = xml.Unmarshal(raw, &d)
		if e != nil {
			return d, status, errors.New("WebDAV XML yanıtı geçersiz")
		}
		return d, status, nil
	}
	return davList{}, 429, errors.New("Sunucu bekleme sınırından sonra liste alınamadı")
}
func goodProp(r davResponse) (davProp, bool) {
	for _, p := range r.Props {
		if strings.Contains(p.Status, " 200 ") {
			return p.Prop, true
		}
	}
	return davProp{}, false
}
func hrefURL(href, base string) (*url.URL, error) {
	b, e := url.Parse(base)
	if e != nil {
		return nil, e
	}
	u, e := url.Parse(href)
	if e != nil {
		return nil, e
	}
	v := b.ResolveReference(u)
	if v.Scheme != b.Scheme || v.Host != b.Host || v.User != nil || v.RawQuery != "" || v.Fragment != "" {
		return nil, errors.New("Paylaşım dışına yönlendiren dosya yolu")
	}
	for _, piece := range strings.Split(v.Path, "/") {
		if piece == "." || piece == ".." {
			return nil, errors.New("Geçersiz uzak dosya yolu")
		}
	}
	return v, nil
}
func parseHashes(items ...string) (map[string]string, error) {
	out := map[string]string{}
	for _, item := range items {
		for _, part := range strings.Fields(strings.ReplaceAll(item, ",", " ")) {
			a := strings.SplitN(part, ":", 2)
			if len(a) != 2 {
				continue
			}
			alg := strings.ToLower(strings.ReplaceAll(a[0], "-", ""))
			if hashLength(alg) == 0 {
				continue
			}
			if e := addHash(out, alg, strings.ToLower(a[1])); e != nil {
				return nil, e
			}
		}
	}
	return out, nil
}
func scan(ctx context.Context, client *http.Client, gate *limiter, s share) (endpoint, []remoteFile, error) {
	var ep endpoint
	var root davList
	var e error
	for i, try := range s.endpoints() {
		var status int
		root, status, e = propfind(ctx, client, gate, try, try.root)
		if e == nil {
			ep = try
			break
		}
		// Only a missing alternative endpoint may be tried; never hammer an explicitly forbidden share.
		if i == 0 && (status == 404 || status == 401) {
			continue
		}
		return ep, nil, e
	}
	if e != nil {
		return ep, nil, e
	}
	if len(root.Responses) == 0 {
		return ep, nil, errors.New("Paylaşım boş veya listelenemedi")
	}
	rootURL, e := hrefURL(root.Responses[0].Href, ep.root)
	if e != nil {
		return ep, nil, e
	}
	rootProp, ok := goodProp(root.Responses[0])
	if !ok || rootProp.Resource.Collection == nil {
		return ep, nil, errors.New("Paylaşım kök dizini doğrulanamadı")
	}
	basePath := strings.TrimSuffix(rootURL.Path, "/")
	if basePath == "" {
		return ep, nil, errors.New("Paylaşım kökü geçersiz")
	}
	type dir struct {
		address string
		list    *davList
	}
	q := []dir{{rootURL.String(), &root}}
	visited := map[string]bool{}
	names := map[string]bool{}
	files := []remoteFile{}
	for len(q) > 0 {
		if ctx.Err() != nil {
			return ep, nil, ctx.Err()
		}
		item := q[0]
		q = q[1:]
		if visited[item.address] {
			continue
		}
		visited[item.address] = true
		if len(visited) > 20000 {
			return ep, nil, errors.New("Dizin sayısı güvenlik sınırını aştı")
		}
		var list davList
		if item.list != nil {
			list = *item.list
		} else {
			list, _, e = propfind(ctx, client, gate, ep, item.address)
			if e != nil {
				return ep, nil, e
			}
		}
		current, _ := url.Parse(item.address)
		for _, row := range list.Responses {
			p, ok := goodProp(row)
			if !ok {
				return ep, nil, errors.New("Eksik dosya metadata kaydı")
			}
			u, e := hrefURL(row.Href, item.address)
			if e != nil {
				return ep, nil, e
			}
			if strings.TrimSuffix(u.Path, "/") == strings.TrimSuffix(current.Path, "/") {
				continue
			}
			if !strings.HasPrefix(u.Path, basePath+"/") {
				return ep, nil, errors.New("Paylaşım dışı dosya yolu")
			}
			rel := strings.TrimSuffix(strings.TrimPrefix(u.Path, basePath+"/"), "/")
			if err := validRel(rel); err != nil {
				return ep, nil, err
			}
			if strings.TrimSuffix(path.Dir(strings.TrimSuffix(u.Path, "/")), "/") != strings.TrimSuffix(current.Path, "/") {
				return ep, nil, errors.New("Depth:1 dışındaki uzak dosya reddedildi")
			}
			key := strings.ToLower(rel)
			if names[key] {
				return ep, nil, errors.New("Dosya adı çakışması (Windows uyumluluğu)")
			}
			names[key] = true
			if p.Resource.Collection != nil {
				q = append(q, dir{u.String(), nil})
				continue
			}
			size, e := strconv.ParseInt(strings.TrimSpace(p.Size), 10, 64)
			if e != nil || size < 0 {
				return ep, nil, errors.New("Kaynak dosya boyutu doğrulanamadı")
			}
			hashes, e := parseHashes(append(p.Checksums.Items, p.Checksums.Text)...)
			if e != nil {
				return ep, nil, e
			}
			files = append(files, remoteFile{rel, u.String(), size, strings.TrimSpace(p.ETag), hashes})
			if len(files) > 100000 {
				return ep, nil, errors.New("Dosya sayısı güvenlik sınırını aştı")
			}
		}
	}
	if len(files) == 0 {
		return ep, nil, errors.New("İndirilebilir dosya bulunamadı")
	}
	return ep, files, nil
}
