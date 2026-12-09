package web

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xaaha/kapi/internal/attach"
	"github.com/xaaha/kapi/internal/eventlog"
	"github.com/xaaha/kapi/internal/page"
	"github.com/xaaha/kapi/internal/render"
	"github.com/xaaha/kapi/internal/settings"
	"github.com/xaaha/kapi/internal/web/app"
)

const (
	token    = "s3cret"
	oldToken = "0123456789abcdef0123456789abcdef"
)

type fakePages struct {
	mu    sync.Mutex
	home  string
	paths map[string]string
	logs  map[string]*eventlog.Log
	pages map[string]*page.Store
	files *attach.Store

	tabs    int
	changed chan struct{}
	moved   map[string]string

	deleted   map[string]string
	lifeError error
}

func (f *fakePages) Delete(id string) (app.Deleted, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lifeError != nil {
		return app.Deleted{}, f.lifeError
	}
	path, ok := f.paths[id]
	if !ok {
		return app.Deleted{}, fs.ErrNotExist
	}
	if f.deleted == nil {
		f.deleted = map[string]string{}
	}
	f.deleted[id] = path
	delete(f.paths, id)
	return app.Deleted{ID: id, Title: page.Title(path)}, nil
}

func (f *fakePages) Restore(id string) (app.Deleted, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lifeError != nil {
		return app.Deleted{}, f.lifeError
	}
	path, ok := f.deleted[id]
	if !ok {
		return app.Deleted{}, fs.ErrNotExist
	}
	delete(f.deleted, id)
	f.paths[id] = path
	return app.Deleted{ID: id, Title: page.Title(path)}, nil
}

func (f *fakePages) Missing(id string) (app.Missing, bool) {
	path, err := f.PagePath(id)
	if err != nil {
		return app.Missing{}, false
	}
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		return app.Missing{}, false
	}
	c, _ := page.LatestCopy(f.home, path)
	return app.Missing{ID: id, Path: path, Title: page.Title(path), Rev: c.Rev, At: c.At}, true
}

func (f *fakePages) Recover(id string) (app.Missing, error) {
	path, err := f.PagePath(id)
	if err != nil {
		return app.Missing{}, err
	}
	c, err := page.Recover(f.home, path)
	if err != nil {
		return app.Missing{}, err
	}
	return app.Missing{ID: id, Path: path, Title: page.Title(path), Rev: c.Rev, At: c.At}, nil
}

func (f *fakePages) Viewing(string) func() { return func() {} }

func (f *fakePages) Reopened(string) bool { return false }

func (f *fakePages) Library() (string, []string, error) {
	return "~/kapi/library", []string{"Work"}, nil
}

func (f *fakePages) Save(path, folder string) (string, error) {
	if _, err := settings.CheckFolder(folder); err != nil {
		return "", err
	}
	return path, nil
}

func (f *fakePages) Unsave(string) error { return nil }

func (f *fakePages) End(path string) (eventlog.Event, error) {
	_, l, err := f.Page(page.ID(path))
	if err != nil {
		return eventlog.Event{}, err
	}
	return l.End("human")
}

func (f *fakePages) Tab() func() {
	f.mu.Lock()
	f.tabs++
	f.mu.Unlock()
	return func() {
		f.mu.Lock()
		f.tabs--
		f.mu.Unlock()
	}
}

func (f *fakePages) Changes() <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.changed == nil {
		f.changed = make(chan struct{})
	}
	return f.changed
}

func (f *fakePages) change() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.changed != nil {
		close(f.changed)
		f.changed = nil
	}
}

func (f *fakePages) tabCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tabs
}

func (f *fakePages) Index() ([]app.Page, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []app.Page
	for id, path := range f.paths {
		out = append(out, app.Page{ID: id, Path: path, Title: page.Title(path)})
	}
	return out, nil
}

func (f *fakePages) Attachments() *attach.Store {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.files == nil {
		f.files = attach.New(filepath.Join(f.home, "pages"))
	}
	return f.files
}

func (f *fakePages) PagePath(id string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path, ok := f.paths[id]
	if !ok {
		return "", fs.ErrNotExist
	}
	return path, nil
}

func (f *fakePages) Page(id string) (*page.Store, *eventlog.Log, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if to, ok := f.moved[id]; ok {
		return nil, nil, &page.MovedError{To: to}
	}
	path, ok := f.paths[id]
	if !ok {
		return nil, nil, fs.ErrNotExist
	}
	if st, ok := f.pages[id]; ok {
		return st, f.logs[id], nil
	}
	l, err := eventlog.Open(filepath.Join(f.home, "pages", id))
	if err != nil {
		return nil, nil, err
	}
	st, err := page.Open(f.home, path, l)
	if err != nil {
		return nil, nil, err
	}
	f.pages[id], f.logs[id] = st, l
	return st, l, nil
}

func (f *fakePages) close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, l := range f.logs {
		l.Close()
	}
}

type site struct {
	t      *testing.T
	srv    *httptest.Server
	web    *Server
	pages  *fakePages
	path   string
	id     string
	client *http.Client
}

func newSite(t *testing.T, src string) *site {
	t.Helper()
	return newSiteNamed(t, "plan.html", src)
}

func newSiteNamed(t *testing.T, name, src string) *site {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	id := page.ID(path)
	pages := &fakePages{home: filepath.Join(dir, "home"), paths: map[string]string{id: path}, logs: map[string]*eventlog.Log{}, pages: map[string]*page.Store{}}
	t.Cleanup(pages.close)
	srv := httptest.NewUnstartedServer(nil)
	web := New(pages, settings.NewFile(filepath.Join(dir, "settings.json"), render.HasPalette), token, srv.Listener.Addr().String(), [][32]byte{sha256.Sum256([]byte(oldToken))})
	srv.Config.Handler = web
	srv.Start()
	t.Cleanup(srv.Close)
	s := &site{t: t, srv: srv, web: web, pages: pages, path: path, id: id, client: &http.Client{}}
	if resp := s.get("/p/" + id + "/"); resp.code != http.StatusOK {
		t.Fatalf("first load: %d", resp.code)
	}
	return s
}

type got struct {
	code   int
	header http.Header
	body   string
}

func (s *site) get(path string) got {
	s.t.Helper()
	return s.raw("GET", "/"+token+path, nil)
}

func (s *site) raw(method, path string, header http.Header) got {
	s.t.Helper()
	r, err := http.NewRequest(method, s.srv.URL+path, strings.NewReader("{}"))
	if err != nil {
		s.t.Fatal(err)
	}
	for k, v := range header {
		r.Header[k] = v
	}
	resp, err := s.client.Do(r)
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		s.t.Fatal(err)
	}
	return got{resp.StatusCode, resp.Header, string(b)}
}

func (s *site) post(path, body string) (int, map[string]any) {
	s.t.Helper()
	r, err := http.NewRequest("POST", s.srv.URL+"/"+token+"/p/"+s.id+path, strings.NewReader(body))
	if err != nil {
		s.t.Fatal(err)
	}
	r.Header.Set("Origin", s.srv.URL)
	r.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(r)
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		s.t.Fatalf("POST %s: %s, body is not JSON: %v", path, resp.Status, err)
	}
	return resp.StatusCode, out
}

func (s *site) events() []eventlog.Event {
	s.t.Helper()
	_, l, err := s.pages.Page(s.id)
	if err != nil {
		s.t.Fatal(err)
	}
	events, _ := l.After(0)
	return events
}

func TestAnOldTokenOnAPageGetsARestartNotice(t *testing.T) {
	s := newSite(t, `<p data-kapi-id="aaaaaaaa">a</p>`)
	const old = oldToken
	const never = "fedcba9876543210fedcba9876543210"
	for _, tc := range []struct{ path, reopen string }{
		{"/" + old + "/p/" + s.id + "/", "kapi open " + s.path},
		{"/" + old + "/p/" + s.id + "/events", "kapi open " + s.path},
		{"/" + old + "/p/" + s.id + "/notes", "kapi open " + s.path},
		{"/" + old + "/p/" + s.id + "/resolve", "kapi open " + s.path},
		{"/" + old + "/p/" + s.id + "/delete-notes", "kapi open " + s.path},
		{"/" + old + "/p/" + s.id + "/end", "kapi open " + s.path},
		{"/" + old + "/p/" + s.id + "/files", "kapi open " + s.path},
		{"/" + old + "/p/" + s.id + "/images", "kapi open " + s.path},
		{"/" + old + "/p/" + s.id + "/export/html", "kapi open " + s.path},
		{"/" + old + "/p/" + s.id + "/export/markdown", "kapi open " + s.path},
		{"/" + old + "/p/0123456789abcdef/", "kapi open <page>"},
		{"/" + never + "/p/" + s.id + "/", "kapi open <page>"},
		{"/" + never + "/p/" + s.id + "/events", "kapi open <page>"},
		{"/x/p/" + s.id + "/", "kapi open <page>"},
	} {
		resp := s.raw("GET", tc.path, nil)
		var body map[string]string
		if err := json.Unmarshal([]byte(resp.body), &body); err != nil {
			t.Fatalf("GET %s: %d %q is not JSON", tc.path, resp.code, resp.body)
		}
		if resp.code != http.StatusForbidden || body["error"] != "kapi restarted" || body["reopen"] != tc.reopen || len(body) != 2 {
			t.Errorf("GET %s: %d %v, want 403 with reopen %q", tc.path, resp.code, body, tc.reopen)
		}
		if strings.Contains(resp.body, token) || strings.Contains(resp.body, old) || strings.Contains(resp.body, never) {
			t.Errorf("GET %s: body %q carries a token", tc.path, resp.body)
		}
	}
	for _, p := range []string{"/" + old + "/static/kapi.js", "/" + old + "/p/" + s.id + "/blocks/aaaaaaaa"} {
		if resp := s.raw("GET", p, nil); resp.code != http.StatusForbidden || strings.Contains(resp.body, "restarted") {
			t.Errorf("GET %s: %d %q, want a plain 403", p, resp.code, resp.body)
		}
	}
}

func TestEveryPathNeedsTheTokenAsItsFirstSegment(t *testing.T) {
	s := newSite(t, `<p data-kapi-id="aaaaaaaa">a</p>`)
	for _, path := range []string{
		"/p/" + s.id + "/",
		"/static/kapi.js",
		"/nope/p/" + s.id + "/",
		"/" + token + "x/p/" + s.id + "/",
		"/p/" + s.id + "/?t=" + token,
		"/x/" + token + "/p/" + s.id + "/",
	} {
		resp := s.raw("GET", path, nil)
		if resp.code != http.StatusForbidden {
			t.Errorf("GET %s: %d, want 403", path, resp.code)
		}
	}
	resp := s.raw("POST", "/nope/p/"+s.id+"/messages", nil)
	if resp.code != http.StatusForbidden {
		t.Errorf("POST with a wrong token: %d, want 403", resp.code)
	}
	if n := len(s.events()); n != 0 {
		t.Errorf("%d events appended by refused requests", n)
	}
}

func TestPostsFromAnotherOriginOrNotJSONAreRefused(t *testing.T) {
	src := `<p data-kapi-id="aaaaaaaa">a</p><kapi-form data-kapi-id="ffffffff" name="env"></kapi-form>`
	s := newSite(t, src)
	before, err := os.ReadFile(s.path)
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(s.srv.Listener.Addr().(*net.TCPAddr).Port)
	bodies := map[string]string{
		"ops":      `{"rev":1,"op":{"kind":"delete","id":"aaaaaaaa"}}`,
		"messages": `{"kind":"message","text":"x"}`,
		"answers":  `{"form":"env","values":{}}`,
	}
	for _, h := range []map[string]string{
		{"Content-Type": "application/json"},
		{"Origin": "http://127.0.0.1:1", "Content-Type": "application/json"},
		{"Origin": "http://localhost:" + port, "Content-Type": "application/json"},
		{"Origin": "null", "Content-Type": "application/json"},
		{"Origin": s.srv.URL, "Content-Type": "text/plain"},
		{"Origin": s.srv.URL},
		{"Origin": s.srv.URL + "/", "Content-Type": "application/json"},
	} {
		for path, body := range bodies {
			r, err := http.NewRequest("POST", s.srv.URL+"/"+token+"/p/"+s.id+"/"+path, strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			for k, v := range h {
				r.Header.Set(k, v)
			}
			resp, err := s.client.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("POST %s with %v: %s, want 403", path, h, resp.Status)
			}
		}
	}
	if after, _ := os.ReadFile(s.path); !bytes.Equal(after, before) {
		t.Errorf("a refused op changed the file:\n%s", after)
	}
	if n := len(s.events()); n != 0 {
		t.Errorf("%d events appended by refused posts", n)
	}
	if code, _ := s.post("/messages", `{"kind":"message","text":"same origin"}`); code != http.StatusOK {
		t.Errorf("same-origin JSON post: %d", code)
	}
}

const pageCSP = "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; font-src 'self'; form-action 'none'; base-uri 'none'; frame-ancestors 'none'"

func TestPageStripsAndBlocksSourceThatOverridesTheReferrerPolicy(t *testing.T) {
	payload := `<p data-kapi-id="aaaaaaaa"><img referrerpolicy="unsafe-url" src="http://127.0.0.1:61999/x"></p>` + "\n" + `<meta name="referrer" content="unsafe-url">`
	s := newSite(t, payload)
	resp := s.get("/p/" + s.id + "/")
	for _, leak := range []string{"referrerpolicy", `name="referrer"`, "unsafe-url"} {
		if strings.Contains(resp.body, leak) {
			t.Errorf("page still contains %q:\n%s", leak, resp.body)
		}
	}
	if got := resp.header.Get("Content-Security-Policy"); got != pageCSP {
		t.Errorf("page CSP = %q, want %q", got, pageCSP)
	}
}

func TestUntidyPathsAreRefusedBeforeTheTokenIsStripped(t *testing.T) {
	s := newSite(t, `<p data-kapi-id="aaaaaaaa">a</p>`)
	for _, p := range []string{
		"/" + token + "//p/" + s.id + "/",
		"/" + token + "/p/" + s.id + "//",
		"/" + token + "/p/" + s.id + "/../" + s.id + "/",
		"/" + token + "/p/./" + s.id + "/",
		"/" + token + "/p/" + s.id + "/%2e%2e/" + s.id + "/",
		"//" + token + "/p/" + s.id + "/",
	} {
		conn, err := net.Dial("tcp", s.srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", p, s.srv.Listener.Addr())
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		conn.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("GET %s: %s (Location %q), want 400", p, resp.Status, resp.Header.Get("Location"))
		}
	}
	if resp := s.get("/p/" + s.id + "/"); resp.code != http.StatusOK {
		t.Errorf("tidy path: %d", resp.code)
	}
}

func TestResponsesSetNoCookieAndNoReferrer(t *testing.T) {
	s := newSite(t, `<p data-kapi-id="aaaaaaaa">a</p>`)
	for _, resp := range []got{s.get("/p/" + s.id + "/"), s.get("/static/kapi.js"), s.raw("GET", "/nope/", nil)} {
		if c := resp.header.Values("Set-Cookie"); len(c) != 0 {
			t.Errorf("%d response sets cookies %v", resp.code, c)
		}
		if rp := resp.header.Get("Referrer-Policy"); rp != "no-referrer" {
			t.Errorf("%d response has Referrer-Policy %q", resp.code, rp)
		}
	}
}

func TestAnotherHostIsRefusedEvenWithTheToken(t *testing.T) {
	s := newSite(t, `<p data-kapi-id="aaaaaaaa">a</p>`)
	for _, host := range []string{"evil.example:80", "localhost:" + strconv.Itoa(s.srv.Listener.Addr().(*net.TCPAddr).Port)} {
		r, err := http.NewRequest("GET", s.srv.URL+"/"+token+"/p/"+s.id+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Host = host
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("Host %s: %s, want 403", host, resp.Status)
		}
	}
}

func TestPageServesTheRenderedBodyWithRevisionAndAssets(t *testing.T) {
	s := newSite(t, `<p data-kapi-id="aaaaaaaa">hello &amp; welcome</p>`)
	page := s.get("/p/" + s.id + "/").body
	for _, want := range []string{`<main id="kapi-page" data-rev="1" data-undo="false" data-saved="false" data-path="` + html.EscapeString(s.path) + `">`, `hello &amp; welcome`, `<link rel="stylesheet" href="../../static/chrome.css">`, `<link rel="stylesheet" href="../../static/tables.css">`, `<link rel="stylesheet" href="../../static/confirm.css">`, `<script src="../../static/tables.js" defer></script>`, `<script src="../../static/kapi.js" defer></script>`, `<title>plan</title>`, `<link rel="icon" type="image/svg+xml" href="../../static/favicon.svg">`} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q:\n%s", want, page)
		}
	}
	for _, p := range []string{"/static/search.js", "/static/tables.js", "/static/kapi.js", "/static/chrome.css", "/static/tables.css", "/static/confirm.css", "/static/confirm.js", "/static/logo.svg", "/static/favicon.svg"} {
		if resp := s.get(p); resp.code != http.StatusOK {
			t.Errorf("GET %s: %d", p, resp.code)
		}
	}
	if resp := s.get("/p/0123456789abcdef/"); resp.code != http.StatusNotFound {
		t.Errorf("unknown page: %d", resp.code)
	}
	for _, f := range []string{"hanken-grotesk", "hanken-grotesk-italic", "source-serif-4", "source-serif-4-italic"} {
		resp := s.get("/static/fonts/" + f + ".woff2")
		if resp.code != http.StatusOK || resp.header.Get("Content-Type") != "font/woff2" || !strings.HasPrefix(resp.body, "wOF2") {
			t.Errorf("GET font %s: %d %q", f, resp.code, resp.header.Get("Content-Type"))
		}
	}
	chrome := s.get("/static/chrome.css").body
	for _, want := range []string{`font-family: "Hanken Grotesk"`, `url("fonts/hanken-grotesk.woff2")`, `font-family: "Source Serif 4"`, `url("fonts/source-serif-4.woff2")`} {
		if !strings.Contains(chrome, want) {
			t.Errorf("chrome.css lacks %s", want)
		}
	}
}

func TestThemeScriptRunsBeforeAnyStyle(t *testing.T) {
	s := newSite(t, `<p data-kapi-id="aaaaaaaa">a</p>`)
	page := s.get("/p/" + s.id + "/").body
	head, _, ok := strings.Cut(page, "</head>")
	if !ok {
		t.Fatalf("page has no head:\n%s", page)
	}
	script := strings.Index(head, `<script src="../../static/theme.js"></script>`)
	if script < 0 {
		t.Fatalf("head lacks a blocking theme.js script:\n%s", head)
	}
	for _, later := range []string{"<style>", `<link rel="stylesheet"`} {
		if i := strings.Index(head, later); i < script {
			t.Errorf("%s comes before theme.js (at %d, theme.js at %d)", later, i, script)
		}
	}
	resp := s.get("/static/theme.js")
	if resp.code != http.StatusOK || !strings.Contains(resp.header.Get("Content-Type"), "javascript") {
		t.Fatalf("GET /static/theme.js: %d %q", resp.code, resp.header.Get("Content-Type"))
	}
	if !strings.Contains(resp.body, "prefers-color-scheme: dark") || !strings.Contains(resp.body, "themeChoice") {
		t.Errorf("theme.js does not look like the theme script:\n%s", resp.body)
	}
}

var cssVar = regexp.MustCompile(`var\((--kapi-[a-z0-9-]+)`)
var cssDef = regexp.MustCompile(`(--kapi-[a-z0-9-]+)\s*:`)

func TestEveryColourTokenIsDefined(t *testing.T) {
	chrome, err := static.ReadFile("static/chrome.css")
	if err != nil {
		t.Fatal(err)
	}
	all := string(render.CSS()) + string(chrome)
	defined := map[string]bool{"--kapi-bar-height": true}
	for _, m := range cssDef.FindAllStringSubmatch(all, -1) {
		defined[m[1]] = true
	}
	for _, m := range cssVar.FindAllStringSubmatch(all, -1) {
		if !defined[m[1]] {
			t.Errorf("%s is used but never defined", m[1])
		}
	}
	if hex := regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b`).FindAllString(string(chrome), -1); len(hex) > 0 {
		t.Errorf("chrome.css hard-codes colours %v; use the theme tokens", hex)
	}
}

func TestBlockCarriesTheRevision(t *testing.T) {
	s := newSite(t, `<p data-kapi-id="aaaaaaaa">a</p>`)
	resp := s.get("/p/" + s.id + "/blocks/aaaaaaaa")
	if resp.code != http.StatusOK || resp.header.Get("Kapi-Rev") != "1" {
		t.Errorf("block: %d, Kapi-Rev %q", resp.code, resp.header.Get("Kapi-Rev"))
	}
	if resp := s.get("/p/" + s.id + "/blocks/zzzzzzzz"); resp.code != http.StatusNotFound {
		t.Errorf("unknown block: %d", resp.code)
	}
}

func TestSourceIsTheElementsOuterHTMLAsText(t *testing.T) {
	s := newSite(t, "<p data-kapi-id=\"aaaaaaaa\">a</p>\n<kapi-code data-kapi-id=\"bbbbbbbb\" lang=\"go\">if a &lt; b {}</kapi-code>\n")
	resp := s.get("/p/" + s.id + "/source/bbbbbbbb")
	if resp.code != http.StatusOK || resp.header.Get("Kapi-Rev") != "1" || !strings.HasPrefix(resp.header.Get("Content-Type"), "text/plain") {
		t.Fatalf("source: %d, Kapi-Rev %q, Content-Type %q", resp.code, resp.header.Get("Kapi-Rev"), resp.header.Get("Content-Type"))
	}
	if want := `<kapi-code data-kapi-id="bbbbbbbb" lang="go">if a &lt; b {}</kapi-code>`; resp.body != want {
		t.Errorf("source = %q, want %q", resp.body, want)
	}
	if resp := s.get("/p/" + s.id + "/source/zzzzzzzz"); resp.code != http.StatusNotFound {
		t.Errorf("unknown block: %d", resp.code)
	}
}

func TestInnerSourceIsTheBodyByteForByte(t *testing.T) {
	s := newSite(t, "<kapi-callout data-kapi-id=\"aaaaaaaa\" kind=\"note\">a <em>b</em></kapi-callout>\n<kapi-code data-kapi-id=\"bbbbbbbb\" lang=\"go\">if a < b && c {\n}</kapi-code>\n<pre data-kapi-id=\"cccccccc\"><code class=\"language-go\">plain()</code></pre>\n")
	for id, want := range map[string]string{"aaaaaaaa": "a <em>b</em>", "bbbbbbbb": "if a < b && c {\n}", "cccccccc": "plain()"} {
		resp := s.get("/p/" + s.id + "/source/" + id + "?part=inner")
		if resp.code != http.StatusOK || resp.header.Get("Kapi-Rev") != "1" || !strings.HasPrefix(resp.header.Get("Content-Type"), "text/plain") {
			t.Fatalf("inner source: %d, Kapi-Rev %q, Content-Type %q", resp.code, resp.header.Get("Kapi-Rev"), resp.header.Get("Content-Type"))
		}
		if resp.body != want {
			t.Errorf("inner source of #%s = %q, want %q", id, resp.body, want)
		}
	}
	if resp := s.get("/p/" + s.id + "/source/aaaaaaaa?part=outer"); resp.code != http.StatusBadRequest {
		t.Errorf("unknown part: %d", resp.code)
	}
}

func TestAnInnerEditKeepsTheElementsTags(t *testing.T) {
	s := newSite(t, "<kapi-callout data-kapi-id=\"aaaaaaaa\" kind=\"note\">old</kapi-callout>\n")
	code, out := s.post("/ops", `{"rev":1,"op":{"kind":"edit","id":"aaaaaaaa","inner":"new <strong>text</strong>"}}`)
	if code != http.StatusOK || out["rev"] != 2.0 {
		t.Fatalf("inner edit: %d %v", code, out)
	}
	if resp := s.get("/p/" + s.id + "/source/aaaaaaaa"); resp.body != `<kapi-callout data-kapi-id="aaaaaaaa" kind="note">new <strong>text</strong></kapi-callout>` {
		t.Errorf("source after inner edit = %q", resp.body)
	}
	code, out = s.post("/ops", `{"rev":2,"op":{"kind":"edit","id":"aaaaaaaa","inner":"x</kapi-callout><p>y</p><kapi-callout>"}}`)
	if code != http.StatusUnprocessableEntity || !strings.Contains(fmt.Sprint(out["error"]), "closes the element early") {
		t.Errorf("escaping inner edit: %d %v", code, out)
	}
}

func TestAnUnchangedEditLogsNothing(t *testing.T) {
	s := newSite(t, "<kapi-callout data-kapi-id=\"aaaaaaaa\" kind=\"note\">same</kapi-callout>\n")
	code, out := s.post("/ops", `{"rev":1,"op":{"kind":"edit","id":"aaaaaaaa","inner":"same"}}`)
	if code != http.StatusOK || out["rev"] != 1.0 {
		t.Fatalf("unchanged edit: %d %v, want 200 with rev 1", code, out)
	}
	if ev := s.events(); len(ev) != 0 {
		t.Errorf("events = %+v, want none", ev)
	}
}

func TestATextOpSetsACell(t *testing.T) {
	s := newSite(t, "<kapi-table data-kapi-id=\"aaaaaaaa\"><table><tr><th>a</th></tr><tr><td class=\"x\">b</td></tr></table></kapi-table>\n")
	code, out := s.post("/ops", `{"rev":1,"op":{"kind":"text","id":"aaaaaaaa","parts":[{"id":"aaaaaaaa","row":1,"col":0,"inner":"&lt;c&gt; <code>d</code>"}]}}`)
	if code != http.StatusOK || out["rev"] != 2.0 || out["deferred"] != true || out["seq"] != nil {
		t.Fatalf("text: %d %v", code, out)
	}
	if resp := s.get("/p/" + s.id + "/source/aaaaaaaa"); resp.body != `<kapi-table data-kapi-id="aaaaaaaa"><table><tr><th>a</th></tr><tr><td class="x">&lt;c&gt; <code>d</code></td></tr></table></kapi-table>` {
		t.Errorf("source after text op = %q", resp.body)
	}
	if code, out := s.post("/ops", `{"rev":2,"op":{"kind":"text","id":"aaaaaaaa","parts":[{"id":"aaaaaaaa","inner":"x"}]}}`); code != http.StatusUnprocessableEntity {
		t.Errorf("a text op on the table itself: %d %v, want 422", code, out)
	}
	if ev := s.events(); len(ev) != 0 {
		t.Errorf("events before typing pauses = %+v, want none", ev)
	}
}

func TestAnOpReturnsTheSeqOfTheRevisionEventItLogged(t *testing.T) {
	s := newSite(t, "<p data-kapi-id=\"aaaaaaaa\">a</p>\n")
	s.post("/messages", `{"kind":"message","text":"hello"}`)
	code, out := s.post("/ops", `{"rev":1,"op":{"kind":"archive","id":"aaaaaaaa"}}`)
	ev := s.events()
	if code != http.StatusOK || len(ev) != 2 || ev[1].Kind != "revision" || out["seq"] != float64(ev[1].Seq) {
		t.Fatalf("archive: %d %v, events %+v", code, out, ev)
	}
	code, out = s.post("/ops", `{"rev":2,"op":{"kind":"archive","id":"aaaaaaaa"}}`)
	if _, has := out["seq"]; code != http.StatusOK || has || len(s.events()) != 2 {
		t.Errorf("an op that changes nothing: %d %v, want no seq and no event", code, out)
	}
}

func TestOpsApplyAndLogARevision(t *testing.T) {
	s := newSite(t, "<p data-kapi-id=\"aaaaaaaa\">a</p>\n<p data-kapi-id=\"bbbbbbbb\">see <a href=\"#aaaaaaaa\">a</a></p>\n")
	code, out := s.post("/ops", `{"rev":1,"op":{"kind":"archive","id":"bbbbbbbb"}}`)
	if code != http.StatusOK || out["rev"] != 2.0 {
		t.Fatalf("archive: %d %v", code, out)
	}
	ev := s.events()
	if len(ev) != 1 || ev[0].Author != "human" || ev[0].Kind != "revision" || ev[0].Target != "bbbbbbbb" || ev[0].Text != `archived "see a"` {
		t.Errorf("events = %+v", ev)
	}

	code, out = s.post("/ops", `{"rev":1,"op":{"kind":"delete","id":"bbbbbbbb"}}`)
	if code != http.StatusConflict || out["rev"] != 2.0 {
		t.Errorf("stale op: %d %v, want 409 with rev 2", code, out)
	}
	code, out = s.post("/ops", `{"rev":2,"op":{"kind":"delete","id":"aaaaaaaa"}}`)
	if code != http.StatusUnprocessableEntity || !strings.Contains(out["error"].(string), "link") {
		t.Errorf("delete of a linked element: %d %v, want 422", code, out)
	}
	code, out = s.post("/ops", `{"rev":2,"op":{"kind":"undo"}}`)
	if code != http.StatusOK || out["rev"] != 3.0 {
		t.Errorf("undo: %d %v", code, out)
	}
	if b, _ := os.ReadFile(s.path); strings.Contains(string(b), "data-kapi-state") {
		t.Errorf("undo left the file at %s", b)
	}
	code, out = s.post("/ops", `{"rev":3,"op":{"kind":"move","id":"aaaaaaaa"}}`)
	if code != http.StatusOK || out["rev"] != 4.0 {
		t.Errorf("move: %d %v", code, out)
	}
	ev = s.events()
	if len(ev) != 3 {
		t.Fatalf("%d events, want 3: refused ops log nothing", len(ev))
	}
	for _, e := range ev[1:] {
		if e.Target != "" {
			t.Errorf("%s revision has target %q, want none so the browser refetches the page", e.Text, e.Target)
		}
	}
}

func TestAStaleOpAfterAFileEditLogsTheEditAndReturns409(t *testing.T) {
	for name, edit := range map[string]func(t *testing.T, path, src string){"new mtime": editFile, "same size and mtime": editKeepingStamp} {
		t.Run(name, func(t *testing.T) {
			s := newSite(t, `<p data-kapi-id="aaaaaaaa">a</p>`)
			edit(t, s.path, `<p data-kapi-id="aaaaaaaa">b</p>`)
			code, out := s.post("/ops", `{"rev":1,"op":{"kind":"archive","id":"aaaaaaaa"}}`)
			if code != http.StatusConflict || out["rev"] != 2.0 {
				t.Fatalf("op over a file edit: %d %v, want 409 rev 2", code, out)
			}
			if b, _ := os.ReadFile(s.path); string(b) != `<p data-kapi-id="aaaaaaaa">b</p>` {
				t.Errorf("file = %s, want the agent's edit kept", b)
			}
			ev := s.events()
			if len(ev) != 1 || ev[0].Author != "file" || ev[0].Kind != "revision" || ev[0].Target != "aaaaaaaa" {
				t.Errorf("events = %+v, want one file revision on #aaaaaaaa", ev)
			}
		})
	}
}

func TestAnEditThatLeavesADanglingLinkIs422(t *testing.T) {
	s := newSite(t, `<p data-kapi-id="aaaaaaaa">a</p>`)
	code, out := s.post("/ops", `{"rev":1,"op":{"kind":"edit","id":"aaaaaaaa","html":"<p><a href=\"#zzzzzzzz\">z</a></p>"}}`)
	if code != http.StatusUnprocessableEntity || !strings.Contains(fmt.Sprint(out["error"]), "#zzzzzzzz") {
		t.Errorf("edit adding a dangling link: %d %v, want 422 naming #zzzzzzzz", code, out)
	}
}

func TestAnOpWithoutAnIDIs422(t *testing.T) {
	s := newSite(t, `<h1 data-kapi-id="hhhhhhhh">Plan <b>bold</b></h1>`)
	code, out := s.post("/ops", `{"rev":1,"op":{"kind":"edit","id":"","html":"<b>x</b>"}}`)
	if code != http.StatusUnprocessableEntity || !strings.Contains(fmt.Sprint(out["error"]), "id") {
		t.Errorf("edit with no id: %d %v, want 422", code, out)
	}
	if b, _ := os.ReadFile(s.path); strings.Contains(string(b), `data-kapi-id=""`) {
		t.Errorf("file = %s", b)
	}
}

func TestASaveIsNotRefusedWhenOnlyAnotherBlockChanged(t *testing.T) {
	s := newSite(t, "<p data-kapi-id=\"aaaaaaaa\">a</p>\n<p data-kapi-id=\"bbbbbbbb\">b</p>\n")
	editFile(t, s.path, "<p data-kapi-id=\"aaaaaaaa\">a</p>\n<p data-kapi-id=\"bbbbbbbb\">b, by the agent</p>\n")
	if code, out := s.post("/ops", `{"rev":1,"op":{"kind":"edit","id":"aaaaaaaa","html":"<p>a, by the human</p>"}}`); code != http.StatusOK || out["rev"] != 3.0 {
		t.Errorf("save on an untouched block: %d %v, want 200 rev 3", code, out)
	}
	if code, out := s.post("/ops", `{"rev":1,"op":{"kind":"archive","id":"bbbbbbbb"}}`); code != http.StatusConflict || out["rev"] != 3.0 {
		t.Errorf("op on the block the agent changed: %d %v, want 409 rev 3", code, out)
	}
}

func TestPageAndOpsSayWhetherThereIsAnythingToUndo(t *testing.T) {
	s := newSite(t, `<p data-kapi-id="aaaaaaaa">a</p>`)
	if page := s.get("/p/" + s.id + "/").body; !strings.Contains(page, `data-undo="false"`) {
		t.Fatalf("fresh page should offer no undo: %.300s", page)
	}
	code, out := s.post("/ops", `{"rev":1,"op":{"kind":"archive","id":"aaaaaaaa"}}`)
	if code != http.StatusOK || out["undo"] != true {
		t.Fatalf("archive: %d %v, want undo true", code, out)
	}
	if page := s.get("/p/" + s.id + "/").body; !strings.Contains(page, `data-undo="true"`) {
		t.Errorf("page after an op should offer undo: %.300s", page)
	}
	if resp := s.get("/p/" + s.id + "/blocks/aaaaaaaa"); resp.header.Get("Kapi-Undo") != "true" {
		t.Errorf("block Kapi-Undo = %q, want true", resp.header.Get("Kapi-Undo"))
	}
	code, out = s.post("/ops", `{"rev":2,"op":{"kind":"undo"}}`)
	if code != http.StatusOK || out["undo"] != false {
		t.Errorf("undo: %d %v, want undo false", code, out)
	}
}

func TestUndoAcrossAFileEditIs422(t *testing.T) {
	s := newSite(t, `<p data-kapi-id="aaaaaaaa">a</p>`)
	if code, _ := s.post("/ops", `{"rev":1,"op":{"kind":"archive","id":"aaaaaaaa"}}`); code != http.StatusOK {
		t.Fatalf("archive: %d", code)
	}
	editFile(t, s.path, `<p data-kapi-id="aaaaaaaa" data-kapi-state="archived">a, by the agent</p>`)
	code, out := s.post("/ops", `{"rev":3,"op":{"kind":"undo"}}`)
	if code != http.StatusUnprocessableEntity || !strings.Contains(fmt.Sprint(out["error"]), "changed outside the browser") {
		t.Errorf("undo across a file edit: %d %v, want 422", code, out)
	}
	if b, _ := os.ReadFile(s.path); !strings.Contains(string(b), "by the agent") {
		t.Errorf("file = %s, want the agent's edit kept", b)
	}
}

func editKeepingStamp(t *testing.T, path, src string) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
}

func editFile(t *testing.T, path, src string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
}

func TestKeptTellsTheAgentWhichVersionOfABlockTheHumanKept(t *testing.T) {
	s := newSite(t, `<p data-kapi-id="aaaaaaaa">a</p>`)
	if code, out := s.post("/kept", `{"block":"aaaaaaaa","kept":"mine"}`); code != http.StatusOK || out["seq"] != 1.0 {
		t.Errorf("kept mine: %d %v", code, out)
	}
	if code, out := s.post("/kept", `{"block":"aaaaaaaa","kept":"theirs"}`); code != http.StatusOK || out["seq"] != 2.0 {
		t.Errorf("kept theirs: %d %v", code, out)
	}
	for _, body := range []string{`{"block":"aaaaaaaa","kept":"both"}`, `{"kept":"mine"}`} {
		if code, _ := s.post("/kept", body); code != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d, want 422", body, code)
		}
	}
	ev := s.events()
	if len(ev) != 2 || ev[0].Author != "human" || ev[0].Kind != "kept" || ev[0].Target != "aaaaaaaa" || ev[0].Text != "mine" || ev[1].Text != "theirs" {
		t.Errorf("events = %+v", ev)
	}
}

func TestMessagesAndAnswersAppendEvents(t *testing.T) {
	s := newSite(t, `<kapi-form data-kapi-id="ffffffff" name="env"><kapi-choice data-kapi-id="cccccccc" name="where"><kapi-opt data-kapi-id="oooooooo" value="prod">Prod</kapi-opt></kapi-choice></kapi-form>`)
	if code, out := s.post("/messages", `{"kind":"message","target":"ffffffff","text":"why prod?"}`); code != http.StatusOK || out["seq"] != 1.0 {
		t.Errorf("message: %d %v", code, out)
	}
	if code, _ := s.post("/messages", `{"kind":"message","text":"  "}`); code != http.StatusUnprocessableEntity {
		t.Errorf("empty message: %d, want 422", code)
	}
	if code, _ := s.post("/messages", `{"kind":"answer","text":"x"}`); code != http.StatusUnprocessableEntity {
		t.Errorf("message with another kind: %d, want 422", code)
	}
	if code, out := s.post("/answers", `{"form":"env","values":{"where":["prod"]}}`); code != http.StatusOK || out["seq"] != 2.0 {
		t.Errorf("answer: %d %v", code, out)
	}
	if code, _ := s.post("/answers", `{"form":"nope","values":{}}`); code != http.StatusUnprocessableEntity {
		t.Errorf("answer to an unknown form: %d, want 422", code)
	}
	if code, _ := s.post("/answers", `not json`); code != http.StatusBadRequest {
		t.Errorf("bad body: %d, want 400", code)
	}
	ev := s.events()
	if len(ev) != 2 || ev[0].Author != "human" || ev[0].Target != "ffffffff" || ev[0].Text != "why prod?" {
		t.Fatalf("events = %+v", ev)
	}
	if ev[1].Kind != "answer" || ev[1].Target != "ffffffff" || ev[1].Text != `{"form":"env","values":{"where":["prod"]}}` {
		t.Errorf("answer event = %+v", ev[1])
	}
}

func TestNotesAppendAsOneBatchWithTheirQuotes(t *testing.T) {
	s := newSite(t, `<p data-kapi-id="aaaaaaaa">One</p><p data-kapi-id="bbbbbbbb">Two</p>`)
	body := `{"notes":[{"target":"aaaaaaaa","quote":"One","prefix":"","suffix":"","text":"why?"},` +
		`{"target":"aaaaaaaa,bbbbbbbb","part":"row 2, Owner","quote":"One Two","prefix":"x","suffix":"y","text":"merge these"}],"text":"and tidy up"}`
	if code, out := s.post("/notes", body); code != http.StatusOK || out["seq"] != 3.0 {
		t.Fatalf("notes: %d %v", code, out)
	}
	ev := s.events()
	if len(ev) != 3 {
		t.Fatalf("events = %+v", ev)
	}
	if e := ev[1]; e.Kind != "note" || e.Author != "human" || e.Target != "aaaaaaaa,bbbbbbbb" || e.Part != "row 2, Owner" ||
		e.Quote != "One Two" || e.Prefix != "x" || e.Suffix != "y" || e.Text != "merge these" {
		t.Errorf("second note = %+v", e)
	}
	if e := ev[2]; e.Kind != "message" || e.Target != "" || e.Text != "and tidy up" {
		t.Errorf("trailing message = %+v", e)
	}
	for _, bad := range []string{
		`{"notes":[]}`,
		`{"notes":[],"text":"  "}`,
		`{"notes":[{"target":"aaaaaaaa","text":" "}]}`,
		`{"notes":[{"target":"","text":"no target"}]}`,
		`{"notes":[{"target":"aaaaaaaa","text":"ok"},{"target":"aaaaaaaa","text":""}]}`,
	} {
		if code, _ := s.post("/notes", bad); code != http.StatusUnprocessableEntity {
			t.Errorf("POST /notes %s: %d, want 422", bad, code)
		}
	}
	if n := len(s.events()); n != 3 {
		t.Errorf("rejected batches appended events: %d, want 3", n)
	}
	if code, out := s.post("/notes", `{"notes":[],"text":"just a message"}`); code != http.StatusOK || out["seq"] != 4.0 {
		t.Errorf("message without notes: %d %v", code, out)
	}
	if e := s.events()[3]; e.Kind != "message" || e.Text != "just a message" {
		t.Errorf("message without notes = %+v", e)
	}
}

type sse struct {
	t    *testing.T
	msgs chan [2]string
}

func (s *site) stream(ctx context.Context, lastID string) *sse {
	s.t.Helper()
	r, err := http.NewRequestWithContext(ctx, "GET", s.srv.URL+"/"+token+"/p/"+s.id+"/events", nil)
	if err != nil {
		s.t.Fatal(err)
	}
	if lastID != "" {
		r.Header.Set("Last-Event-ID", lastID)
	}
	resp, err := s.client.Do(r) //nolint:bodyclose // the reader goroutine closes it
	if err != nil {
		s.t.Fatal(err)
	}
	if ct := resp.Header.Get("Content-Type"); resp.StatusCode != http.StatusOK || ct != "text/event-stream" {
		s.t.Fatalf("events: %s %q", resp.Status, ct)
	}
	out := &sse{t: s.t, msgs: make(chan [2]string, 16)}
	go func() {
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		var id string
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "event:") {
				out.msgs <- [2]string{"named", line}
			}
			if v, ok := strings.CutPrefix(line, "id: "); ok {
				id = v
			}
			if line == "" {
				id = ""
			}
			if v, ok := strings.CutPrefix(line, "data: "); ok {
				out.msgs <- [2]string{id, v}
			}
		}
		close(out.msgs)
	}()
	return out
}

func (e *sse) raw() (id, data string) {
	e.t.Helper()
	select {
	case m, ok := <-e.msgs:
		if !ok {
			e.t.Fatal("stream closed")
		}
		return m[0], m[1]
	case <-time.After(5 * time.Second):
		e.t.Fatal("no message within 5s")
	}
	return "", ""
}

func TestTheStreamSendsReadPositionsWithoutAnID(t *testing.T) {
	s := newSite(t, `<p data-kapi-id="aaaaaaaa">a</p>`)
	s.post("/messages", `{"kind":"message","text":"one"}`)
	s.post("/messages", `{"kind":"message","text":"two"}`)
	_, l, err := s.pages.Page(s.id)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	live := s.stream(ctx, "")
	for _, want := range []string{"1", "2"} {
		if id, _ := live.raw(); id != want {
			t.Fatalf("event id %q, want %s", id, want)
		}
	}
	if err := l.Ack("agent", 1); err != nil {
		t.Fatal(err)
	}
	if id, data := live.raw(); id != "" || data != `{"kind":"read","reader":"agent","seq":1}` {
		t.Fatalf("after an ack: id %q data %s, want a read message with no id", id, data)
	}
	s.post("/messages", `{"kind":"message","text":"three"}`)
	if id, _ := live.raw(); id != "3" {
		t.Fatalf("event after the read message has id %q, want 3", id)
	}

	again := s.stream(ctx, "3")
	if id, data := again.raw(); id != "" || data != `{"kind":"read","reader":"agent","seq":1}` {
		t.Fatalf("a reconnect starts with id %q data %s, want the current read position", id, data)
	}
}

func TestTheStreamSendsTheQueuedPositionApartFromTheReadOne(t *testing.T) {
	s := newSite(t, `<p data-kapi-id="aaaaaaaa">a</p>`)
	s.post("/messages", `{"kind":"message","text":"one"}`)
	s.post("/messages", `{"kind":"message","text":"two"}`)
	_, l, err := s.pages.Page(s.id)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	live := s.stream(ctx, "2")
	if err := l.Queue("agent", 2); err != nil {
		t.Fatal(err)
	}
	if id, data := live.raw(); id != "" || data != `{"kind":"queued","reader":"agent","seq":2}` {
		t.Fatalf("after a queue: id %q data %s, want a queued message with no id", id, data)
	}
	if err := l.Ack("agent", 1); err != nil {
		t.Fatal(err)
	}
	if _, data := live.raw(); data != `{"kind":"read","reader":"agent","seq":1}` {
		t.Fatalf("after an ack: data %s, want the read position alone", data)
	}

	again := s.stream(ctx, "2")
	for _, want := range []string{`{"kind":"queued","reader":"agent","seq":2}`, `{"kind":"read","reader":"agent","seq":1}`} {
		if _, data := again.raw(); data != want {
			t.Fatalf("a reconnect sent %s, want %s", data, want)
		}
	}
}

func TestReservedReadersSendNoReadPosition(t *testing.T) {
	s := newSite(t, `<p data-kapi-id="aaaaaaaa">a</p>`)
	s.post("/messages", `{"kind":"message","text":"one"}`)
	_, l, err := s.pages.Page(s.id)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []string{"human", "kapi", "agent"} {
		if err := l.Ack(r, 1); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st := s.stream(ctx, "1")
	if _, data := st.raw(); data != `{"kind":"read","reader":"agent","seq":1}` {
		t.Errorf("first read message = %s, want only the agent's", data)
	}
	s.post("/messages", `{"kind":"message","text":"two"}`)
	if id, _ := st.raw(); id != "2" {
		t.Errorf("next message has id %q, want the event 2 and no read position for human or kapi", id)
	}
}

func (e *sse) next() (string, eventlog.Event) {
	e.t.Helper()
	select {
	case m, ok := <-e.msgs:
		if !ok {
			e.t.Fatal("stream closed")
		}
		var ev eventlog.Event
		if err := json.Unmarshal([]byte(m[1]), &ev); err != nil {
			e.t.Fatal(err)
		}
		return m[0], ev
	case <-time.After(5 * time.Second):
		e.t.Fatal("no event within 5s")
	}
	return "", eventlog.Event{}
}

func TestEventsResumeAfterLastEventID(t *testing.T) {
	s := newSite(t, `<p data-kapi-id="aaaaaaaa">a</p>`)
	for _, text := range []string{"one", "two", "three"} {
		s.post("/messages", `{"kind":"message","text":"`+text+`"}`)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	all := s.stream(ctx, "")
	if id, ev := all.next(); id != "1" || ev.Text != "one" {
		t.Errorf("fresh stream starts at %s %q, want 1 one", id, ev.Text)
	}

	resumed := s.stream(ctx, "2")
	if id, ev := resumed.next(); id != "3" || ev.Seq != 3 || ev.Text != "three" {
		t.Fatalf("resumed stream starts at %s %+v, want 3", id, ev)
	}
	s.post("/messages", `{"kind":"message","text":"live"}`)
	if id, ev := resumed.next(); id != "4" || ev.Text != "live" {
		t.Errorf("live event = %s %+v", id, ev)
	}

	r, err := http.NewRequest("GET", s.srv.URL+"/"+token+"/p/"+s.id+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Last-Event-ID", "x")
	resp, err := s.client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("bad Last-Event-ID: %s", resp.Status)
	}
}

func TestTheStreamSendsMessagesAndNotesFormattedAlongsideTheirText(t *testing.T) {
	s := newSite(t, `<p data-kapi-id="aaaaaaaa">a</p>`)
	s.post("/messages", `{"kind":"message","text":"Left:\n\n1. **review**\n2. <script>x</script>"}`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	live := s.stream(ctx, "")
	var first struct {
		Text string `json:"text"`
		HTML string `json:"html"`
	}
	if _, data := live.raw(); json.Unmarshal([]byte(data), &first) != nil || first.Text != "Left:\n\n1. **review**\n2. <script>x</script>" {
		t.Fatalf("message event = %s", data)
	}
	if want := "<p>Left:</p>\n<ol>\n<li><strong>review</strong></li>\n<li>\n&lt;script&gt;x&lt;/script&gt;\n</li>\n</ol>"; first.HTML != want {
		t.Errorf("html = %q, want %q", first.HTML, want)
	}
	tooLong := strings.Repeat("word ", maxFormattedText/5+1)
	deep := strings.Repeat("> ", 600) + "x"
	for _, e := range []eventlog.Event{{Kind: "answer", Text: `{"a":1}`}, {Kind: "revision", Text: "edited in the file"}, {Kind: "message", Text: "  "}, {Kind: "message", Text: tooLong}, {Kind: "message", Text: deep}} {
		if got := messageHTML(&e); got != "" {
			t.Errorf("%s %q formatted as %q, want plain text only", e.Kind, e.Text, got)
		}
	}
	if got := messageHTML(&eventlog.Event{Kind: eventlog.KindNote, Text: "*why*"}); got != "<p><em>why</em></p>" {
		t.Errorf("note html = %q", got)
	}
}

func TestPollStreamsAFileEditAsARevision(t *testing.T) {
	s := newSite(t, "<p data-kapi-id=\"aaaaaaaa\">a</p>\n")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.web.Poll(ctx, 20*time.Millisecond)
	events := s.stream(ctx, "")

	editFile(t, s.path, "<p data-kapi-id=\"aaaaaaaa\">a</p>\n<p>new</p>\n")
	_, ev := events.next()
	if ev.Kind != "revision" || ev.Author != "file" || ev.Target != "" || ev.Text != "edited in the file" {
		t.Errorf("event = %+v, want a file revision with no target", ev)
	}
	if page := s.get("/p/" + s.id + "/").body; !strings.Contains(page, `data-rev="2"`) {
		t.Errorf("page after the edit:\n%s", page)
	}
}

func TestNotesRecordTheirRevisionAndRepliesNameNotes(t *testing.T) {
	s := newSite(t, `<p data-kapi-id="aaaaaaaa">One</p>`)
	if code, out := s.post("/notes", `{"rev":1,"notes":[{"target":"aaaaaaaa","text":"why?"}],"text":"hi"}`); code != http.StatusOK || out["seq"] != 2.0 {
		t.Fatalf("notes: %d %v", code, out)
	}
	if code, _ := s.post("/ops", `{"rev":1,"op":{"kind":"edit","id":"aaaaaaaa","inner":"Uno"}}`); code != http.StatusOK {
		t.Fatalf("edit: %d", code)
	}
	for _, bad := range []string{
		`{"notes":[{"target":"aaaaaaaa","re":[2],"text":"a message is not a note"}]}`,
		`{"notes":[{"target":"aaaaaaaa","re":[1,99],"text":"no such note"}]}`,
	} {
		if code, _ := s.post("/notes", bad); code != http.StatusUnprocessableEntity {
			t.Errorf("POST /notes %s: %d, want 422", bad, code)
		}
	}
	if code, _ := s.post("/notes", `{"rev":9,"notes":[{"target":"aaaaaaaa","re":[1],"text":"and now?"}]}`); code != http.StatusOK {
		t.Fatalf("reply note: %d", code)
	}
	ev := s.events()
	if e := ev[0]; e.Rev != 1 {
		t.Errorf("note rev = %d, want 1", e.Rev)
	}
	if e := ev[len(ev)-1]; e.Kind != "note" || e.Rev != 2 || len(e.Re) != 1 || e.Re[0] != 1 {
		t.Errorf("reply note = %+v, want rev 2, the current one, and re [1]", e)
	}
}

func TestDeleteNotesNamesOneOrManyNotes(t *testing.T) {
	s := newSite(t, `<p data-kapi-id="aaaaaaaa">One</p>`)
	s.post("/notes", `{"notes":[{"target":"aaaaaaaa","text":"first"},{"target":"aaaaaaaa","text":"second"}]}`)
	for _, bad := range []string{`{"notes":[]}`, `{"notes":[0]}`, `{"notes":[9]}`} {
		if code, _ := s.post("/delete-notes", bad); code != http.StatusUnprocessableEntity {
			t.Errorf("POST /delete-notes %s: %d, want 422", bad, code)
		}
	}
	if code, out := s.post("/delete-notes", `{"notes":[2,1,2]}`); code != http.StatusOK || out["seq"] != 3.0 {
		t.Fatalf("delete notes: %d %v", code, out)
	}
	if e := s.events()[2]; e.Kind != eventlog.KindDeleteNotes || e.Author != "human" || !slices.Equal(e.Re, []uint64{1, 2}) {
		t.Errorf("delete notes = %+v", e)
	}
}

func TestResolveNamesANoteAndBlocksComeBackAtAPastRevision(t *testing.T) {
	s := newSite(t, `<p data-kapi-id="aaaaaaaa">One</p>`)
	s.post("/notes", `{"notes":[{"target":"aaaaaaaa","text":"why?"}],"text":"hi"}`)
	for _, bad := range []string{`{"note":2}`, `{"note":0}`, `{"note":7}`} {
		if code, _ := s.post("/resolve", bad); code != http.StatusUnprocessableEntity {
			t.Errorf("POST /resolve %s: %d, want 422", bad, code)
		}
	}
	if code, out := s.post("/resolve", `{"note":1}`); code != http.StatusOK || out["seq"] != 3.0 {
		t.Fatalf("resolve: %d %v", code, out)
	}
	if e := s.events()[2]; e.Kind != "resolve" || e.Author != "human" || len(e.Re) != 1 || e.Re[0] != 1 {
		t.Errorf("resolve = %+v", e)
	}
	if code, _ := s.post("/ops", `{"rev":1,"op":{"kind":"edit","id":"aaaaaaaa","inner":"Uno"}}`); code != http.StatusOK {
		t.Fatalf("edit: %d", code)
	}
	old := s.get("/p/" + s.id + "/blocks/aaaaaaaa?rev=1")
	if old.code != http.StatusOK || !strings.Contains(old.body, ">One<") || old.header.Get("Kapi-Rev") != "1" {
		t.Errorf("block at rev 1: %d %q rev %q", old.code, old.body, old.header.Get("Kapi-Rev"))
	}
	if now := s.get("/p/" + s.id + "/blocks/aaaaaaaa?rev=2"); !strings.Contains(now.body, ">Uno<") {
		t.Errorf("block at rev 2: %q", now.body)
	}
	for q, want := range map[string]int{"0": http.StatusNotFound, "3": http.StatusNotFound, "x": http.StatusBadRequest} {
		if got := s.get("/p/" + s.id + "/blocks/aaaaaaaa?rev=" + q); got.code != want {
			t.Errorf("rev=%s: %d, want %d", q, got.code, want)
		}
	}
}

var onePixel, _ = base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==")

func (s *site) upload(body []byte, contentType, origin string) (int, map[string]any) {
	s.t.Helper()
	return s.uploadTo("/files", body, contentType, origin)
}

func (s *site) uploadTo(route string, body []byte, contentType, origin string) (int, map[string]any) {
	s.t.Helper()
	r, err := http.NewRequest("POST", s.srv.URL+"/"+token+"/p/"+s.id+route, bytes.NewReader(body))
	if err != nil {
		s.t.Fatal(err)
	}
	r.Header.Set("Origin", origin)
	r.Header.Set("Content-Type", contentType)
	resp, err := s.client.Do(r)
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestImagesUploadServeAndRideOnNotesAndMessages(t *testing.T) {
	s := newSite(t, `<p data-kapi-id="aaaaaaaa">One</p>`)
	code, out := s.upload(onePixel, "image/png", s.srv.URL)
	name, _ := out["name"].(string)
	if code != http.StatusOK || out["mime"] != "image/png" || !strings.HasSuffix(name, ".png") {
		t.Fatalf("upload: %d %v", code, out)
	}
	got := s.get("/p/" + s.id + "/files/" + name)
	if got.code != http.StatusOK || got.body != string(onePixel) || got.header.Get("Content-Type") != "image/png" || got.header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("serve: %d %q %v", got.code, got.header.Get("Content-Type"), got.header)
	}
	for _, bad := range []struct {
		body        []byte
		contentType string
		origin      string
		want        int
	}{
		{[]byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`), "image/svg+xml", s.srv.URL, http.StatusUnsupportedMediaType},
		{[]byte("hello"), "image/png", s.srv.URL, http.StatusUnsupportedMediaType},
		{onePixel, "image/png", "http://evil.example", http.StatusForbidden},
		{onePixel, "text/plain", s.srv.URL, http.StatusForbidden},
		{bytes.Repeat([]byte{0x89}, attach.MaxBytes+1), "image/png", s.srv.URL, http.StatusRequestEntityTooLarge},
	} {
		if code, _ := s.upload(bad.body, bad.contentType, bad.origin); code != bad.want {
			t.Errorf("upload %s from %s: %d, want %d", bad.contentType, bad.origin, code, bad.want)
		}
	}
	for _, p := range []string{"/files/../page.txt", "/files/page.txt", "/files/00000000000000000000000000000000.png"} {
		if got := s.get("/p/" + s.id + p); got.code == http.StatusOK {
			t.Errorf("GET %s served %q", p, got.body)
		}
	}

	if code, out := s.post("/notes", `{"notes":[{"target":"aaaaaaaa","files":["`+name+`"],"text":""}],"files":["`+name+`"],"text":""}`); code != http.StatusOK {
		t.Fatalf("image-only note and message: %d %v", code, out)
	}
	if code, out := s.post("/messages", `{"kind":"message","files":["`+name+`"],"text":""}`); code != http.StatusOK {
		t.Fatalf("image-only message: %d %v", code, out)
	}
	path, _ := s.pages.Attachments().Path(s.id, name)
	for i, e := range s.events() {
		if len(e.Files) != 1 || e.Files[0] != path {
			t.Errorf("event %d files = %v, want [%s]", i+1, e.Files, path)
		}
	}
	for _, bad := range []string{
		`{"notes":[{"target":"aaaaaaaa","files":["ffffffffffffffffffffffffffffffff.png"],"text":"x"}]}`,
		`{"notes":[{"target":"aaaaaaaa","files":["../../page.txt"],"text":"x"}]}`,
		`{"notes":[{"target":"aaaaaaaa","text":" "}]}`,
	} {
		if code, _ := s.post("/notes", bad); code != http.StatusUnprocessableEntity {
			t.Errorf("POST /notes %s: %d, want 422", bad, code)
		}
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if code, _ := s.post("/notes", `{"notes":[{"target":"aaaaaaaa","files":["`+name+`"],"text":"ok"},{"target":"aaaaaaaa","files":["ffffffffffffffffffffffffffffffff.png"],"text":"x"}]}`); code != http.StatusUnprocessableEntity {
		t.Errorf("a batch with one missing image: %d, want 422", code)
	}
	if info, _ := os.Stat(path); !info.ModTime().Equal(old) {
		t.Error("a refused batch still marked its other images used")
	}
	if code, _ := s.post("/messages", `{"kind":"message","files":["ffffffffffffffffffffffffffffffff.png"],"text":"x"}`); code != http.StatusUnprocessableEntity {
		t.Errorf("message with a missing image: %d, want 422", code)
	}
	if n := len(s.events()); n != 3 {
		t.Errorf("refused sends appended events: %d, want 3", n)
	}
}

func TestEachNoteAndTheMessageKeepTheirOwnImages(t *testing.T) {
	s := newSite(t, `<p data-kapi-id="aaaaaaaa">One</p>`)
	var names []string
	for i := range 9 {
		img := append(append([]byte{}, onePixel...), byte(i))
		code, out := s.upload(img, "image/png", s.srv.URL)
		if code != http.StatusOK {
			t.Fatalf("upload %d: %d %v", i, code, out)
		}
		names = append(names, out["name"].(string))
	}
	list := func(n ...string) string { return `["` + strings.Join(n, `","`) + `"]` }
	body := `{"notes":[{"target":"aaaaaaaa","files":` + list(names[0:4]...) + `,"text":"a"},{"target":"aaaaaaaa","files":` + list(names[4], names[4], names[4], names[4], names[4]) + `,"text":"b"}],"files":` + list(names[5:9]...) + `,"text":"c"}`
	if code, out := s.post("/notes", body); code != http.StatusOK {
		t.Fatalf("two notes and a message, 4 images each at most: %d %v", code, out)
	}
	path := func(n string) string { p, _ := s.pages.Attachments().Path(s.id, n); return p }
	want := [][]string{{path(names[0]), path(names[1]), path(names[2]), path(names[3])}, {path(names[4])}, {path(names[5]), path(names[6]), path(names[7]), path(names[8])}}
	for i, e := range s.events() {
		if !slices.Equal(e.Files, want[i]) {
			t.Errorf("event %d files = %v, want %v in the order sent", i+1, e.Files, want[i])
		}
	}
	if code, _ := s.post("/notes", `{"notes":[{"target":"aaaaaaaa","text":"x"}],"files":`+list(names[0:5]...)+`,"text":"c"}`); code != http.StatusUnprocessableEntity {
		t.Errorf("five images on the trailing message: %d, want 422", code)
	}
	if code, _ := s.post("/messages", `{"kind":"message","files":`+list(names[0:5]...)+`,"text":"c"}`); code != http.StatusUnprocessableEntity {
		t.Errorf("five images on a message: %d, want 422", code)
	}
}

func TestPageImagesLiveNextToThePageAndAnOpAddsThem(t *testing.T) {
	s := newSite(t, `<p data-kapi-id="aaaaaaaa">One</p>`)
	code, out := s.uploadTo("/images", onePixel, "image/png", s.srv.URL)
	name, _ := out["name"].(string)
	if code != http.StatusOK || !strings.HasSuffix(name, ".png") {
		t.Fatalf("upload: %d %v", code, out)
	}
	stored := filepath.Join(filepath.Dir(s.path), "plan.files", name)
	if info, err := os.Stat(stored); err != nil || !modeIs(info, 0o644) {
		t.Fatalf("stored next to the page: %v %v", info, err)
	}
	code, out = s.post("/ops", `{"rev":1,"op":{"kind":"image","id":"aaaaaaaa","src":"`+name+`"}}`)
	ids, _ := out["ids"].([]any)
	if code != http.StatusOK || len(ids) != 1 {
		t.Fatalf("image op: %d %v, want the new figure's id", code, out)
	}
	page := s.get("/p/" + s.id + "/")
	if !regexp.MustCompile(`<figure data-kapi-id="` + ids[0].(string) + `"[^>]*><img src="\./plan\.files/` + name + `"`).MatchString(page.body) {
		t.Errorf("the page does not show the image: %s", page.body)
	}
	got := s.get("/p/" + s.id + "/plan.files/" + name)
	if got.code != http.StatusOK || got.body != string(onePixel) || got.header.Get("Content-Type") != "image/png" {
		t.Errorf("serve: %d %q", got.code, got.header.Get("Content-Type"))
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(s.path), "plan.files", "secret.png"), onePixel, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/other.files/" + name, "/plan.files/secret.png", "/plan.files/" + strings.TrimSuffix(name, ".png") + ".svg", "/plan.html/x"} {
		if got := s.get("/p/" + s.id + p); got.code != http.StatusNotFound {
			t.Errorf("GET %s: %d, want 404", p, got.code)
		}
	}
	if code, _ := s.uploadTo("/images", []byte("<svg/>"), "image/svg+xml", s.srv.URL); code != http.StatusUnsupportedMediaType {
		t.Errorf("svg page image: %d", code)
	}
	if code, _ := s.uploadTo("/images", onePixel, "image/png", "http://evil.example"); code != http.StatusForbidden {
		t.Errorf("cross-site page image: %d", code)
	}
}

func TestD23ExportMarkdownDownloadsAFileOrAZipWhenThePageShowsImages(t *testing.T) {
	s := newSiteNamed(t, "my plan.html", `<h1 data-kapi-id="aaaaaaaa">Plan</h1>`)
	got := s.get("/p/" + s.id + "/export/markdown")
	if got.code != http.StatusOK || got.body != "# Plan\n" || got.header.Get("Content-Type") != "text/markdown; charset=utf-8" ||
		got.header.Get("Content-Disposition") != `attachment; filename="my plan.md"` || got.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("plain export: %d %q %v", got.code, got.body, got.header)
	}
	_, out := s.uploadTo("/images", onePixel, "image/png", s.srv.URL)
	name, _ := out["name"].(string)
	if code, out := s.post("/ops", `{"rev":1,"op":{"kind":"image","id":"aaaaaaaa","src":"`+name+`"}}`); code != http.StatusOK {
		t.Fatalf("image op: %d %v", code, out)
	}
	got = s.get("/p/" + s.id + "/export/markdown")
	if got.code != http.StatusOK || got.header.Get("Content-Type") != "application/zip" || got.header.Get("Content-Disposition") != `attachment; filename="my plan.zip"` {
		t.Fatalf("export with an image: %d %v", got.code, got.header)
	}
	z, err := zip.NewReader(strings.NewReader(got.body), int64(len(got.body)))
	if err != nil || len(z.File) != 2 || z.File[0].Name != "my plan.md" || z.File[1].Name != "images/"+name {
		t.Fatalf("zip: %v %v", z, err)
	}
	for i, want := range []string{"# Plan\n\n![](images/" + name + ")\n", string(onePixel)} {
		rc, err := z.File[i].Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(rc)
		rc.Close()
		if err != nil || string(b) != want {
			t.Errorf("%s = %q, want %q", z.File[i].Name, b, want)
		}
	}
	if got := s.raw("GET", "/p/"+s.id+"/export/markdown", nil); got.code != http.StatusForbidden {
		t.Errorf("export without the token: %d", got.code)
	}
}

func TestSelectedBlockExportsThroughTheSameMarkdownRenderer(t *testing.T) {
	s := newSite(t, `<p data-kapi-id="aaaaaaaa">Intro</p><kapi-table data-kapi-id="bbbbbbbb"><table><tr><th>Shard</th><th>Rows</th></tr><tr><td>beta</td><td>10</td></tr></table></kapi-table>`)
	got := s.get("/p/" + s.id + "/export/markdown?block=bbbbbbbb")
	want := "| Shard | Rows |\n| --- | --- |\n| beta | 10 |\n"
	if got.code != http.StatusOK || got.body != want || got.header.Get("Content-Type") != "text/markdown; charset=utf-8" || got.header.Get("Content-Disposition") != "" || got.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("block markdown: %d %q %v", got.code, got.body, got.header)
	}
	if got := s.get("/p/" + s.id + "/export/markdown?block=missing"); got.code != http.StatusNotFound {
		t.Errorf("missing block: %d", got.code)
	}
}

func TestAFoldedHeadingExportsItsWholeSectionAsMarkdown(t *testing.T) {
	s := newSite(t, `<h2 data-kapi-id="aaaaaaaa">First</h2><p data-kapi-id="bbbbbbbb">One.</p><h3 data-kapi-id="cccccccc">Detail</h3><p data-kapi-id="dddddddd">More.</p><h2 data-kapi-id="eeeeeeee">Second</h2><p data-kapi-id="ffffffff">Two.</p>`)
	if got, want := s.get("/p/"+s.id+"/export/markdown?block=aaaaaaaa&section=1").body, "## First\n\nOne.\n\n### Detail\n\nMore.\n"; got != want {
		t.Errorf("section markdown = %q, want %q", got, want)
	}
	if got, want := s.get("/p/"+s.id+"/export/markdown?block=aaaaaaaa").body, "## First\n"; got != want {
		t.Errorf("heading markdown = %q, want %q", got, want)
	}
	if got := s.get("/p/" + s.id + "/export/markdown?block=bbbbbbbb&section=1"); got.code != http.StatusUnprocessableEntity {
		t.Errorf("section of a paragraph: %d %q", got.code, got.body)
	}
}

func TestASelectedRowOrColumnExportsAsMarkdown(t *testing.T) {
	s := newSite(t, `<kapi-table data-kapi-id="bbbbbbbb"><table><tr><th>Shard</th><th>Rows</th></tr><tr><td>beta</td><td>10</td></tr><tr><td><code>alpha</code></td><td>9</td></tr></table></kapi-table>`)
	if got, want := s.get("/p/"+s.id+"/export/markdown?block=bbbbbbbb&row=2").body, "| Shard | Rows |\n| --- | --- |\n| `alpha` | 9 |\n"; got != want {
		t.Errorf("row markdown = %q, want %q", got, want)
	}
	if got, want := s.get("/p/"+s.id+"/export/markdown?block=bbbbbbbb&col=1").body, "| Rows |\n| --- |\n| 10 |\n| 9 |\n"; got != want {
		t.Errorf("column markdown = %q, want %q", got, want)
	}
	for _, q := range []string{"row=3", "row=x", "col=2", "col=x"} {
		if got := s.get("/p/" + s.id + "/export/markdown?block=bbbbbbbb&" + q); got.code == http.StatusOK {
			t.Errorf("%s: %d %q", q, got.code, got.body)
		}
	}
}

func TestAColumnOfAMergedTableExplainsWhyItCannotBeCopied(t *testing.T) {
	s := newSite(t, `<kapi-table data-kapi-id="bbbbbbbb"><table><tr><th>A</th><th>B</th></tr><tr><td colspan="2">x</td></tr></table></kapi-table>`)
	got := s.get("/p/" + s.id + "/export/markdown?block=bbbbbbbb&col=0")
	if got.code != http.StatusUnprocessableEntity || !strings.Contains(got.body, "merged cells") {
		t.Errorf("merged column: %d %q", got.code, got.body)
	}
}

func TestPageTitleOmitsTheHTMLSuffixAndEscapesTheName(t *testing.T) {
	s := newSiteNamed(t, "Quarterly & plan.HTML", `<p data-kapi-id="aaaaaaaa">Report</p>`)
	if got := s.get("/p/" + s.id + "/").body; !strings.Contains(got, "<title>Quarterly &amp; plan</title>") {
		t.Errorf("page title includes the extension or is not escaped:\n%s", got)
	}
}

func TestExportHTMLDownloadsTheRenderedPageWithItsImagesInside(t *testing.T) {
	name := "0123456789abcdef0123456789abcdef.png"
	s := newSite(t, `<h1 data-kapi-id="aaaaaaaa">Plan &amp; notes</h1><figure data-kapi-id="bbbbbbbb"><img src="./plan.files/`+name+`" alt=""></figure>`)
	if err := os.MkdirAll(filepath.Join(filepath.Dir(s.path), "plan.files"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(s.path), "plan.files", name), onePixel, 0o600); err != nil {
		t.Fatal(err)
	}
	got := s.get("/p/" + s.id + "/export/html")
	if got.code != http.StatusOK || got.header.Get("Content-Type") != "text/html; charset=utf-8" || got.header.Get("Content-Disposition") != "attachment; filename=plan.html" || got.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("export: %d %v", got.code, got.header)
	}
	for _, want := range []string{"<title>plan</title>", "Plan &amp; notes", `src="data:image/png;base64,` + base64.StdEncoding.EncodeToString(onePixel) + `"`} {
		if !strings.Contains(got.body, want) {
			t.Errorf("the export is missing %q:\n%s", want, got.body)
		}
	}
	for _, leak := range []string{token, "kapi.js", "chrome.css", "data-kapi-selected", "plan.files/"} {
		if strings.Contains(got.body, leak) {
			t.Errorf("the export carries %q:\n%s", leak, got.body)
		}
	}
	if err := os.WriteFile(s.path, []byte(`<h1 data-kapi-id="aaaaaaaa">Renamed</h1>`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := s.get("/p/" + s.id + "/export/html"); !strings.Contains(got.body, "Renamed") {
		t.Errorf("the export missed an edit made in the file: %s", got.body)
	}
	if got := s.get("/p/0123456789abcdef/export/html"); got.code != http.StatusNotFound {
		t.Errorf("export of an unknown page: %d", got.code)
	}
}

func TestExportRefusesAPageWithMissingImagesAndHasNoHubLimit(t *testing.T) {
	gone := "ffffffffffffffffffffffffffffffff.png"
	s := newSite(t, `<figure data-kapi-id="aaaaaaaa"><img src="./plan.files/`+gone+`" alt=""></figure>`)
	got := s.get("/p/" + s.id + "/export/html")
	if got.code != http.StatusUnprocessableEntity || strings.TrimSpace(got.body) != "the page shows images that are missing from plan.files: "+gone || got.header.Get("Content-Disposition") != "" {
		t.Errorf("export with a missing image: %d %q %v", got.code, got.body, got.header)
	}
	big := "0123456789abcdef0123456789abcdef.png"
	data := append(append([]byte{}, onePixel...), make([]byte, 9<<20)...)
	if err := os.MkdirAll(filepath.Join(filepath.Dir(s.path), "plan.files"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(s.path), "plan.files", big), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.path, []byte(`<figure data-kapi-id="aaaaaaaa"><img src="./plan.files/`+big+`" alt=""></figure>`), 0o600); err != nil {
		t.Fatal(err)
	}
	got = s.get("/p/" + s.id + "/export/html")
	if got.code != http.StatusOK || len(got.body) <= 10<<20 || !strings.Contains(got.body, base64.StdEncoding.EncodeToString(data)) {
		t.Errorf("export of a page over the hub limit: %d, %d bytes", got.code, len(got.body))
	}
}

func TestThePagePathIsEscapedInItsAttribute(t *testing.T) {
	s := newSite(t, `<p data-kapi-id="aaaaaaaa">a</p>`)
	name, escaped := `a"<b>&'.html`, `a&#34;&lt;b&gt;&amp;&#39;.html`
	if runtime.GOOS == "windows" {
		name, escaped = `a&'b.html`, `a&amp;&#39;b.html`
	}
	path := filepath.Join(filepath.Dir(s.path), name)
	if err := os.WriteFile(path, []byte(`<p data-kapi-id="aaaaaaaa">a</p>`), 0o600); err != nil {
		t.Fatal(err)
	}
	id := page.ID(path)
	s.pages.paths[id] = path
	got := s.get("/p/" + id + "/")
	want := ` data-path="` + filepath.Dir(s.path) + string(filepath.Separator) + escaped + `">`
	if got.code != http.StatusOK || !strings.Contains(got.body, want) {
		t.Errorf("page %d, want %s in:\n%s", got.code, want, got.body)
	}
}

func TestHumanNotesMessagesAndAnswersTouchThePageButReadingItDoesNot(t *testing.T) {
	s := newSite(t, `<kapi-form data-kapi-id="ffffffff" name="env"><kapi-choice data-kapi-id="cccccccc" name="where"><kapi-opt data-kapi-id="oooooooo" value="prod">Prod</kapi-opt></kapi-choice></kapi-form><p data-kapi-id="aaaaaaaa">One</p>`)
	st, _, err := s.pages.Page(s.id)
	if err != nil {
		t.Fatal(err)
	}
	touched := func() time.Time {
		return st.Lifecycle().Touched
	}
	last := touched()
	for _, step := range []struct {
		how   string
		do    func()
		moves bool
	}{
		{"loading the page", func() { s.get("/p/" + s.id + "/") }, false},
		{"exporting markdown", func() { s.get("/p/" + s.id + "/export/markdown") }, false},
		{"a note", func() { s.post("/notes", `{"notes":[{"target":"aaaaaaaa","text":"why?"}]}`) }, true},
		{"resolving it", func() { s.post("/resolve", `{"note":1}`) }, false},
		{"a chat message", func() { s.post("/messages", `{"kind":"message","text":"hello"}`) }, true},
		{"a form answer", func() { s.post("/answers", `{"form":"env","values":{"where":["prod"]}}`) }, true},
		{"a block edit", func() {
			_, rev := st.Source()
			s.post("/ops", fmt.Sprintf(`{"rev":%d,"op":{"kind":"archive","id":"aaaaaaaa"}}`, rev))
		}, true},
	} {
		step.do()
		now := touched()
		if step.moves && !now.After(last) {
			t.Errorf("%s left touched at %v", step.how, now)
		}
		if !step.moves && !now.Equal(last) {
			t.Errorf("%s moved touched from %v to %v", step.how, last, now)
		}
		last = now
	}
}
