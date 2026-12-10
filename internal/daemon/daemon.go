package daemon

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/xaaha/kapi/internal/attach"
	"github.com/xaaha/kapi/internal/eventlog"
	"github.com/xaaha/kapi/internal/page"
	"github.com/xaaha/kapi/internal/render"
	"github.com/xaaha/kapi/internal/settings"
	"github.com/xaaha/kapi/internal/trash"
	"github.com/xaaha/kapi/internal/web"
	"github.com/xaaha/kapi/internal/web/app"
)

var ErrAlreadyRunning = errors.New("daemon already running")

var writeAtomic = page.WriteAtomic

type Request struct {
	Op     string   `json:"op"`
	Page   string   `json:"page"`
	Dir    string   `json:"dir,omitempty"`
	Reader string   `json:"reader,omitempty"`
	Author string   `json:"author,omitempty"`
	Kind   string   `json:"kind,omitempty"`
	Target string   `json:"target,omitempty"`
	Text   string   `json:"text,omitempty"`
	Seq    uint64   `json:"seq,omitempty"`
	Re     []uint64 `json:"re,omitempty"`
	Cut    []uint64 `json:"cut,omitempty"`
	Files  []string `json:"files,omitempty"`
}

type Response struct {
	Error   string           `json:"error,omitempty"`
	Event   *eventlog.Event  `json:"event,omitempty"`
	Events  []eventlog.Event `json:"events,omitempty"`
	Readers []ReaderStatus   `json:"readers,omitempty"`
	Pages   []PageStatus     `json:"pages,omitempty"`
	Index   []app.Page       `json:"index,omitempty"`
	URL     string           `json:"url,omitempty"`
	Notice  string           `json:"notice,omitempty"`
	Shown   bool             `json:"shown,omitempty"`
}

type PageStatus struct {
	Path    string           `json:"path"`
	Readers []ReaderStatus   `json:"readers,omitempty"`
	Error   string           `json:"error,omitempty"`
	Events  []eventlog.Event `json:"events,omitempty"`
	Queued  uint64           `json:"queued,omitempty"`
	Hooked  uint64           `json:"hooked,omitempty"`
	Cut     []uint64         `json:"cut,omitempty"`
	Ended   bool             `json:"ended,omitempty"`
}

type ReaderStatus struct {
	Reader   string    `json:"reader"`
	Attached bool      `json:"attached"`
	Since    time.Time `json:"since,omitzero"`
	Cursor   uint64    `json:"cursor"`
	Pending  int       `json:"pending"`
}

type Server struct {
	home  string
	files *attach.Store

	Browser      func(url string) error
	ReopenExcept string
	Trash        *trash.Bin

	lifecycle sync.Mutex
	deleting  map[string]bool

	now   func() time.Time
	prefs *settings.File

	mu       sync.Mutex
	pages    map[string]*eventlog.Log
	stores   map[string]*page.Store
	attached map[string]map[string]time.Time
	baseURL  string
	reopened map[string]bool
	pending  map[string]*moveJournal
	stopping <-chan struct{}

	viewingMu sync.Mutex
	viewers   map[string]int

	presenceMu sync.Mutex
	presence   map[string]map[string]string
	watchers   map[string]map[string]int

	index indexCache

	tabs tabs

	retention retention
}

func New(home string) *Server {
	s := &Server{
		home:     home,
		files:    attach.New(filepath.Join(home, "pages")),
		now:      time.Now,
		prefs:    settings.NewFile(filepath.Join(home, "settings.json"), render.HasPalette),
		pages:    map[string]*eventlog.Log{},
		stores:   map[string]*page.Store{},
		attached: map[string]map[string]time.Time{},
		reopened: map[string]bool{},
		viewers:  map[string]int{},
		presence: map[string]map[string]string{},
		watchers: map[string]map[string]int{},
		deleting: map[string]bool{},
		Trash:    trash.Folder(filepath.Join(home, "trash")),
	}
	s.prefs.WithPlaces(s.places)
	return s
}

func (s *Server) Attachments() *attach.Store { return s.files }

func (s *Server) sweepFiles(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if err := s.files.Sweep(); err != nil {
			log.Printf("sweep attachments: %v", err)
		}
		s.sweepDeleted(time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func HTTPURLPath(home string) string { return filepath.Join(home, "http.url") }

const maxSocketPath = 103

func SocketPath(home string) string { return filepath.Join(home, "kapi.sock") }

func CheckSocketPath(home string) error {
	if p := SocketPath(home); len(p) > maxSocketPath {
		return fmt.Errorf("socket path is %d bytes, over the %d byte unix limit; set KAPI_HOME to a shorter directory: %s", len(p), maxSocketPath, p)
	}
	return nil
}

func (s *Server) Serve(ctx context.Context) error {
	if err := CheckSocketPath(s.home); err != nil {
		return err
	}
	if err := os.MkdirAll(s.home, 0o700); err != nil {
		return err
	}
	sock := SocketPath(s.home)
	lock, err := os.OpenFile(filepath.Join(s.home, "kapi.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	held, err := lockExclusive(lock)
	if err != nil {
		return err
	}
	if held {
		return fmt.Errorf("%w on %s", ErrAlreadyRunning, sock)
	}
	s.stopping = ctx.Done()
	s.startRetention()
	s.recoverMoves()
	site, token, fresh, err := s.listenHTTP()
	if err != nil {
		return err
	}
	recent := s.takeViewedPages()
	if s.Browser == nil || !fresh {
		recent = nil
	}
	s.mu.Lock()
	for _, p := range recent {
		s.reopened[p.id] = true
	}
	s.mu.Unlock()
	defer s.settleStores()
	stopHTTP, err := s.serveHTTP(ctx, site, token)
	if err != nil {
		return err
	}
	defer stopHTTP()
	go s.tickStores(ctx, time.Second)
	go s.archiveLoop(ctx, archiveEvery)
	var reopening sync.WaitGroup
	defer reopening.Wait()
	reopening.Go(func() { s.reopen(recent) })
	os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return err
	}
	go func() {
		<-ctx.Done()
		ln.Close()
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go s.handle(conn)
	}
}

func (s *Server) openStores() []*page.Store {
	s.mu.Lock()
	defer s.mu.Unlock()
	stores := make([]*page.Store, 0, len(s.stores))
	for _, st := range s.stores {
		stores = append(stores, st)
	}
	return stores
}

func (s *Server) tickStores(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		for _, st := range s.openStores() {
			if err := st.Tick(); err != nil {
				log.Printf("tick %s: %v", st.Path(), err)
			}
		}
	}
}

func (s *Server) settleStores() {
	for _, st := range s.openStores() {
		if err := st.Settle(); err != nil {
			log.Printf("settle %s: %v", st.Path(), err)
		}
	}
}

var savedURL = regexp.MustCompile(`^http://(127\.0\.0\.1:\d+)/[0-9a-f]{32}/\n$`)

func savedAddr(home string) string {
	if b, err := os.ReadFile(HTTPURLPath(home)); err == nil {
		if m := savedURL.FindSubmatch(b); m != nil {
			return string(m[1])
		}
	}
	return "127.0.0.1:0"
}

func (s *Server) listenHTTP() (ln net.Listener, token string, fresh bool, err error) {
	if ln, err = listenFixed(s.home); err != nil {
		return nil, "", false, err
	}
	if ln != nil {
		if token, fresh, err = keptToken(s.home); err != nil {
			ln.Close()
			return nil, "", false, err
		}
		return ln, token, fresh, nil
	}
	if err := os.Remove(TokenPath(s.home)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, "", false, err
	}
	addr := savedAddr(s.home)
	ln, err = net.Listen("tcp", addr)
	if err != nil && addr != "127.0.0.1:0" {
		log.Printf("http: %s is taken (%v); moving to a new port", addr, err)
		ln, err = net.Listen("tcp", "127.0.0.1:0")
	}
	if err != nil {
		return nil, "", false, err
	}
	if token, err = newToken(); err != nil {
		ln.Close()
		return nil, "", false, err
	}
	return ln, token, true, nil
}

func (s *Server) serveHTTP(ctx context.Context, ln net.Listener, token string) (func(), error) {
	host := ln.Addr().String()
	previous, err := rememberToken(s.home, token)
	if err != nil {
		ln.Close()
		return nil, err
	}
	s.mu.Lock()
	s.baseURL = "http://" + host + "/" + token + "/"
	s.mu.Unlock()
	h := web.New(s, s.prefs, token, host, previous)
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
	go func() {
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			log.Printf("http: %v", err)
		}
	}()
	pollCtx, stopPoll := context.WithCancel(ctx)
	go h.Poll(pollCtx, 300*time.Millisecond)
	go s.sweepFiles(pollCtx, time.Hour)
	urlFile := HTTPURLPath(s.home)
	if err := writeAtomic(urlFile, []byte(s.baseURL+"\n")); err != nil {
		stopPoll()
		srv.Close()
		return nil, err
	}
	return func() {
		stopPoll()
		srv.Close()
	}, nil
}

const keptTokens = 3

// rememberToken returns the hashes of the tokens earlier runs issued and adds this run's.
func rememberToken(home, token string) ([][32]byte, error) {
	path := filepath.Join(home, "previous-tokens")
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var previous [][32]byte
	for line := range strings.Lines(string(b)) {
		h, err := hex.DecodeString(strings.TrimSpace(line))
		if err == nil && len(h) == 32 {
			previous = append(previous, [32]byte(h))
		}
	}
	kept := slices.DeleteFunc(slices.Clone(previous), func(h [32]byte) bool { return h == sha256.Sum256([]byte(token)) })
	kept = append(kept, sha256.Sum256([]byte(token)))
	kept = kept[max(0, len(kept)-keptTokens):]
	var out strings.Builder
	for _, h := range kept {
		out.WriteString(hex.EncodeToString(h[:]) + "\n")
	}
	return previous, writeAtomic(path, []byte(out.String()))
}

func (s *Server) page(path string) (*eventlog.Log, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("page path must be absolute: %q", path)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deleting[path] {
		return nil, s.refuseDeleted(path)
	}
	if l, ok := s.pages[path]; ok {
		return l, nil
	}
	if err := s.refuseDeleted(path); err != nil {
		return nil, err
	}
	if err := s.resumePending(path); err != nil {
		return nil, err
	}
	if to, moved := s.movedTo(path); moved {
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			return nil, &page.MovedError{From: path, To: to}
		}
		if err := removeMissing(filepath.Join(s.pageState(path), movedName)); err != nil {
			return nil, err
		}
	}
	dir := filepath.Join(s.home, "pages", page.ID(path))
	l, err := eventlog.Open(dir)
	if err != nil {
		return nil, err
	}
	if err := writeAtomic(filepath.Join(dir, "page.txt"), []byte(path+"\n")); err != nil {
		return nil, err
	}
	if err := clearPresence(l); err != nil {
		return nil, err
	}
	s.pages[path] = l
	return l, nil
}

func (s *Server) current(path string, l *eventlog.Log) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pages[path] == l
}

func clearPresence(l *eventlog.Log) error {
	events, _ := l.After(0)
	last := map[string]string{}
	var readers []string
	for i := range events {
		e := &events[i]
		if e.Kind == eventlog.KindPresence {
			if _, ok := last[e.Author]; !ok {
				readers = append(readers, e.Author)
			}
			last[e.Author] = e.Text
		}
	}
	for _, r := range readers {
		if last[r] == "none" {
			continue
		}
		if _, err := l.Append(&eventlog.Event{Author: r, Kind: eventlog.KindPresence, Text: "none"}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) store(path string) (*page.Store, *eventlog.Log, error) {
	st, l, _, err := s.openStore(path)
	return st, l, err
}

func (s *Server) openStore(path string) (*page.Store, *eventlog.Log, bool, error) {
	l, err := s.page(path)
	if err != nil {
		return nil, nil, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deleting[path] {
		return nil, nil, false, s.refuseDeleted(path)
	}
	if st, ok := s.stores[path]; ok {
		return st, l, false, nil
	}
	st, err := page.Open(s.home, path, l)
	if err != nil {
		return nil, nil, false, err
	}
	s.stores[path] = st
	return st, l, true, nil
}

// Page finds a page kapi has seen by its 16-hex id, for the browser.
func (s *Server) Page(id string) (*page.Store, *eventlog.Log, error) {
	path, err := s.PagePath(id)
	if err != nil {
		return nil, nil, err
	}
	return s.store(path)
}

func (s *Server) PagePath(id string) (string, error) {
	b, err := os.ReadFile(filepath.Join(s.home, "pages", id, "page.txt"))
	if errors.Is(err, os.ErrNotExist) {
		if m, merr := os.ReadFile(filepath.Join(s.home, "pages", id, movedName)); merr == nil {
			from := strings.TrimSuffix(string(m), "\n")
			to, _ := s.movedTo(from)
			return "", &page.MovedError{To: to}
		}
	}
	return strings.TrimSuffix(string(b), "\n"), err
}

func (s *Server) attach(path, reader string, l *eventlog.Log) {
	s.presenceMu.Lock()
	defer s.presenceMu.Unlock()
	if s.watchers[path] == nil {
		s.watchers[path] = map[string]int{}
	}
	s.watchers[path][reader]++
	if s.watchers[path][reader] == 1 {
		s.setAttached(path, reader, true)
		s.setPresenceLocked(path, reader, "watching", l)
	}
}

func (s *Server) detach(path, reader string, l *eventlog.Log) {
	s.presenceMu.Lock()
	defer s.presenceMu.Unlock()
	s.watchers[path][reader]--
	if s.watchers[path][reader] == 0 {
		delete(s.watchers[path], reader)
		s.setAttached(path, reader, false)
		s.setPresenceLocked(path, reader, "none", l)
	}
}

func (s *Server) setPresenceLocked(path, reader, state string, l *eventlog.Log) {
	if s.presence[path] == nil {
		s.presence[path] = map[string]string{}
	}
	prev := s.presence[path][reader]
	if prev == state || (prev == "" && state == "none") {
		return
	}
	s.presence[path][reader] = state
	select {
	case <-l.Gone():
		return
	default:
	}
	if !s.current(path, l) {
		return
	}
	if _, err := l.Append(&eventlog.Event{Author: reader, Kind: eventlog.KindPresence, Text: state}); err != nil {
		log.Printf("presence %s %s: %v", reader, state, err)
	}
}

func (s *Server) handle(conn net.Conn) {
	defer conn.Close()
	dec := json.NewDecoder(bufio.NewReader(conn))
	enc := json.NewEncoder(conn)
	var req Request
	if err := dec.Decode(&req); err != nil {
		if !errors.Is(err, io.EOF) {
			reply(enc, &Response{Error: err.Error()})
		}
		return
	}
	if req.Op == "open" {
		s.open(enc, &req)
		return
	}
	if req.Op == "recover" {
		reply(enc, s.recoverOp(req.Page))
		return
	}
	if req.Op == "inbox" || req.Op == "unwatched" {
		if !filepath.IsAbs(req.Page) {
			reply(enc, &Response{Error: fmt.Sprintf("%s directory must be absolute: %q", req.Op, req.Page)})
			return
		}
		if err := eventlog.CheckReader(req.Reader); err != nil {
			reply(enc, &Response{Error: err.Error()})
			return
		}
		var pages []PageStatus
		var err error
		if req.Op == "inbox" {
			pages, err = s.inbox(req.Page, req.Reader)
		} else {
			pages, err = s.unwatched(req.Page, req.Reader)
		}
		if err != nil {
			reply(enc, &Response{Error: err.Error()})
			return
		}
		reply(enc, &Response{Pages: pages})
		return
	}
	if req.Op == "home" {
		s.mu.Lock()
		resp := &Response{URL: s.baseURL}
		s.mu.Unlock()
		reply(enc, resp)
		return
	}
	if req.Op == "index" {
		index, err := s.Index()
		if err != nil {
			reply(enc, &Response{Error: err.Error()})
			return
		}
		reply(enc, &Response{Index: index})
		return
	}
	if req.Op == "pages" {
		pages, err := s.listPages()
		if err != nil {
			reply(enc, &Response{Error: err.Error()})
			return
		}
		reply(enc, &Response{Pages: pages})
		return
	}
	l, err := s.page(req.Page)
	if err != nil {
		reply(enc, &Response{Error: err.Error()})
		return
	}
	switch req.Op {
	case "pending", "queue", "handover", "seen", "watch", "wait":
		if err := eventlog.CheckReader(req.Reader); err != nil {
			reply(enc, &Response{Error: err.Error()})
			return
		}
	}
	switch req.Op {
	case "image", "gallery":
		if err := eventlog.CheckReader(req.Author); err != nil {
			reply(enc, &Response{Error: err.Error()})
			return
		}
		st, _, err := s.store(req.Page)
		if err != nil {
			reply(enc, &Response{Error: err.Error()})
			return
		}
		var sum page.Summary
		for range 3 {
			_, rev := st.Source()
			op := &page.Op{Kind: req.Op, ID: req.Target, Src: req.Text, Srcs: req.Files}
			if _, sum, err = st.ApplyBy(req.Author, rev, op); !errors.Is(err, page.ErrStale) {
				break
			}
		}
		if err != nil {
			reply(enc, &Response{Error: err.Error()})
			return
		}
		reply(enc, &Response{Event: &eventlog.Event{Seq: sum.Seq, Target: strings.Join(sum.IDs, ","), Text: sum.Text}})
	case "append":
		marks := req.Seq > 0 && req.Author != "" && eventlog.CheckReader(req.Author) == nil
		if queued := l.Queued(req.Author); marks && req.Seq > queued {
			reply(enc, &Response{Error: fmt.Sprintf("--seen #%d was never handed to %s; the last event handed over is #%d, so nothing was sent", req.Seq, req.Author, queued)})
			return
		}
		if req.Kind == eventlog.KindEnd {
			reply(enc, &Response{Error: "an end comes only from End session in the browser, so nothing was sent"})
			return
		}
		if err := l.CheckNotes(req.Re); err != nil {
			reply(enc, &Response{Error: err.Error() + ", so nothing was sent"})
			return
		}
		e, err := l.Append(&eventlog.Event{Author: req.Author, Kind: req.Kind, Target: req.Target, Re: req.Re, Text: req.Text})
		if err != nil {
			reply(enc, &Response{Error: err.Error()})
			return
		}
		if marks {
			if err := l.Ack(e.Author, req.Seq); err != nil {
				reply(enc, &Response{Error: err.Error()})
				return
			}
		}
		reply(enc, &Response{Event: &e})
	case "pending":
		events, through, _ := l.Unseen(req.Reader)
		if err := l.Ack(req.Reader, through); err != nil {
			reply(enc, &Response{Error: err.Error()})
			return
		}
		reply(enc, &Response{Events: events})
	case "seen":
		if req.Seq == 0 {
			reply(enc, &Response{Error: "seen needs the number of the last event you read"})
			return
		}
		if err := ackHanded(l, req.Reader, req.Seq); err != nil {
			reply(enc, &Response{Error: err.Error()})
			return
		}
		reply(enc, &Response{Event: &eventlog.Event{Seq: l.Cursor(req.Reader)}})
	case "queue":
		reply(enc, ackReply(l.Queue(req.Reader, req.Seq)))
	case "handover":
		reply(enc, ackReply(l.Handover(req.Reader, req.Seq, req.Cut)))
	case "status":
		reply(enc, &Response{Readers: s.status(req.Page, l)})
	case "watch":
		s.watch(dec, enc, &req, l)
	case "wait":
		s.wait(dec, enc, &req, l)
	default:
		reply(enc, &Response{Error: fmt.Sprintf("unknown op %q", req.Op)})
	}
}

func (s *Server) open(enc *json.Encoder, req *Request) {
	path := req.Page
	if req.Dir != "" && !filepath.IsAbs(req.Dir) {
		reply(enc, &Response{Error: fmt.Sprintf("open directory must be absolute: %q", req.Dir)})
		return
	}
	if _, err := os.Stat(filepath.Join(s.home, "pages", page.ID(path))); errors.Is(err, os.ErrNotExist) {
		// A path kapi has never seen that is not a file is a typo, not a page: keep it out of kapi ls.
		if _, err := os.Lstat(path); err != nil {
			reply(enc, &Response{Error: err.Error()})
			return
		}
	}
	st, _, opened, err := s.openStore(path)
	if err != nil {
		reply(enc, &Response{Error: err.Error()})
		return
	}
	if req.Dir != "" {
		if err := s.addOpener(path, req.Dir); err != nil {
			reply(enc, &Response{Error: err.Error()})
			return
		}
	}
	s.mu.Lock()
	resp := &Response{URL: s.baseURL + "p/" + page.ID(path) + "/"}
	s.mu.Unlock()
	resp.Shown = s.markOpened(path)
	if opened {
		resp.Notice = st.Conversion()
	}
	reply(enc, resp)
}

func (s *Server) openersPath(path string) string {
	return filepath.Join(s.home, "pages", page.ID(path), "opened-from.txt")
}

func (s *Server) openers(path string) []string {
	b, _ := os.ReadFile(s.openersPath(path))
	var dirs []string
	for line := range strings.Lines(string(b)) {
		dirs = append(dirs, strings.TrimSuffix(line, "\n"))
	}
	return dirs
}

func (s *Server) addOpener(path, dir string) error {
	dir = resolved(dir)
	s.mu.Lock()
	defer s.mu.Unlock()
	dirs := s.openers(path)
	if slices.Contains(dirs, dir) {
		return nil
	}
	return writeAtomic(s.openersPath(path), []byte(strings.Join(append(dirs, dir), "\n")+"\n"))
}

func (s *Server) belongs(dir, path string) bool {
	return within(dir, path) || slices.ContainsFunc(s.openers(path), func(o string) bool { return within(dir, o) })
}

func reply(enc *json.Encoder, resp *Response) {
	if err := enc.Encode(resp); err != nil {
		log.Printf("reply: %v", err)
	}
}

func (s *Server) watch(dec *json.Decoder, enc *json.Encoder, req *Request, l *eventlog.Log) {
	if req.Reader == "" {
		reply(enc, &Response{Error: "watch needs a reader"})
		return
	}
	s.attach(req.Page, req.Reader, l)
	defer s.detach(req.Page, req.Reader, l)

	ack := func(seq uint64) {
		if err := l.Queue(req.Reader, seq); err != nil {
			log.Printf("queue %s %d: %v", req.Reader, seq, err)
		}
	}
	var mu sync.Mutex
	sent := l.Cursor(req.Reader)
	delivered, acked, ownAfter := sent, sent, uint64(0)
	var held []eventlog.Event
	if n := l.Ended(); n != 0 && n <= sent {
		if e, ok := l.Get(n); ok && enc.Encode(Response{Event: &e}) != nil {
			return
		}
	}

	gone := make(chan struct{})
	go func() {
		defer close(gone)
		for {
			var a Request
			if err := dec.Decode(&a); err != nil {
				return
			}
			mu.Lock()
			acked = max(acked, a.Seq)
			through := a.Seq
			if a.Seq >= delivered {
				through = max(through, ownAfter)
			}
			mu.Unlock()
			ack(through)
		}
	}()

	for {
		events, changed := l.After(sent)
		for i := range events {
			e := &events[i]
			sent = e.Seq
			if e.Author == req.Reader {
				if len(held) > 0 {
					continue
				}
				mu.Lock()
				caughtUp := acked >= delivered
				if !caughtUp {
					ownAfter = e.Seq
				}
				mu.Unlock()
				if caughtUp {
					ack(e.Seq)
				}
				continue
			}
			if e.Kind == eventlog.KindPresence || (e.Kind == eventlog.KindEnd && e.Seq != l.Ended()) {
				continue
			}
			if e.Quiet() {
				held = append(held, *e)
				continue
			}
			mu.Lock()
			delivered = e.Seq
			mu.Unlock()
			for j := range held {
				if err := enc.Encode(Response{Event: &held[j]}); err != nil {
					return
				}
			}
			held = nil
			if err := enc.Encode(Response{Event: e}); err != nil {
				return
			}
		}
		select {
		case <-changed:
		case <-gone:
			return
		case <-l.Gone():
			_ = enc.Encode(Response{Error: (&page.MovedError{From: req.Page, To: l.MovedTo()}).Error()})
			return
		}
	}
}

func ackHanded(l *eventlog.Log, reader string, seq uint64) error {
	if queued := l.Queued(reader); seq > queued {
		return fmt.Errorf("#%d was never handed to %s; the last event handed over is #%d", seq, reader, queued)
	}
	return l.Ack(reader, seq)
}

func ackReply(err error) *Response {
	if err != nil {
		return &Response{Error: err.Error()}
	}
	return &Response{}
}

func (s *Server) wait(dec *json.Decoder, enc *json.Encoder, req *Request, l *eventlog.Log) {
	s.attach(req.Page, req.Reader, l)
	defer s.detach(req.Page, req.Reader, l)
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		var discard json.RawMessage
		for {
			if dec.Decode(&discard) != nil {
				return
			}
		}
	}()
	for {
		_, changed := l.After(^uint64(0))
		events, queued, ended := unseenForAgent(l, req.Reader)
		if ended != 0 && !slices.ContainsFunc(events, func(e eventlog.Event) bool { return e.Seq == ended }) {
			if e, ok := l.Get(ended); ok {
				events = slices.Insert(events, 0, e)
			}
		}
		if ended != 0 || slices.ContainsFunc(events, func(e eventlog.Event) bool { return e.Seq > queued && !e.Quiet() }) {
			reply(enc, &Response{Events: events})
			return
		}
		select {
		case <-changed:
		case <-gone:
			return
		case <-s.stopping:
			return
		case <-l.Gone():
			reply(enc, &Response{Error: (&page.MovedError{From: req.Page, To: l.MovedTo()}).Error()})
			return
		}
	}
}

func unseenForAgent(l *eventlog.Log, reader string) (events []eventlog.Event, queued, ended uint64) {
	events, queued, ended = l.Inbox(reader)
	return slices.DeleteFunc(events, func(e eventlog.Event) bool {
		return (e.Author == "file" || e.Author == "kapi") && e.Kind != eventlog.KindRepaired
	}), queued, ended
}

func (s *Server) inbox(dir, reader string) ([]PageStatus, error) {
	dirs, err := s.pageDirs()
	if err != nil {
		return nil, err
	}
	dir = resolved(dir)
	var out []PageStatus
	for _, d := range dirs {
		if d.err != nil || !s.belongs(dir, d.path) {
			continue
		}
		l, err := s.page(d.path)
		if err != nil {
			out = append(out, PageStatus{Path: d.path, Error: err.Error()})
			continue
		}
		if events, queued, ended := unseenForAgent(l, reader); len(events) > 0 {
			out = append(out, PageStatus{Path: d.path, Events: events, Queued: queued, Hooked: l.Hooked(reader), Cut: l.Cut(reader), Ended: ended > 0})
		}
	}
	slices.SortFunc(out, func(a, b PageStatus) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}

func (s *Server) unwatched(dir, reader string) ([]PageStatus, error) {
	s.viewingMu.Lock()
	ids := make([]string, 0, len(s.viewers))
	for id, n := range s.viewers {
		if n > 0 {
			ids = append(ids, id)
		}
	}
	s.viewingMu.Unlock()

	dir = resolved(dir)
	var out []PageStatus
	for _, id := range ids {
		path, err := s.PagePath(id)
		if err != nil || !s.belongs(dir, path) {
			continue
		}
		l, err := s.page(path)
		if err != nil {
			out = append(out, PageStatus{Path: path, Error: err.Error()})
			continue
		}
		if l.Ended() > 0 {
			continue
		}
		readers := s.status(path, l)
		if slices.ContainsFunc(readers, func(r ReaderStatus) bool { return r.Reader == reader && r.Attached }) {
			continue
		}
		out = append(out, PageStatus{Path: path})
	}
	slices.SortFunc(out, func(a, b PageStatus) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}

func within(dir, path string) bool {
	rel, err := filepath.Rel(dir, filepath.Join(resolved(filepath.Dir(path)), filepath.Base(path)))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func resolved(path string) string {
	if r, err := filepath.EvalSymlinks(path); err == nil {
		return r
	}
	return path
}

func (s *Server) setAttached(path, reader string, on bool) {
	defer s.notebookChanged()
	id := page.ID(path)
	marker := filepath.Join(s.home, "pages", id, attachedName)
	s.mu.Lock()
	if s.attached[path] == nil {
		s.attached[path] = map[string]time.Time{}
	}
	if on {
		first := len(s.attached[path]) == 0
		s.attached[path][reader] = time.Now().UTC()
		s.mu.Unlock()
		if first {
			if err := writeAtomic(marker, nil); err != nil {
				log.Printf("attached %s: %v", path, err)
			}
		}
		return
	}
	delete(s.attached[path], reader)
	last := len(s.attached[path]) == 0
	s.mu.Unlock()
	if !last {
		return
	}
	select {
	case <-s.stopping:
		return
	default:
	}
	s.release(id)
	if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("attached %s: %v", path, err)
	}
}

func (s *Server) status(page string, l *eventlog.Log) []ReaderStatus {
	s.mu.Lock()
	attached := maps.Clone(s.attached[page])
	s.mu.Unlock()
	readers := map[string]bool{"agent": true}
	for r := range attached {
		readers[r] = true
	}
	var out []ReaderStatus
	for r := range readers {
		since, on := attached[r]
		out = append(out, ReaderStatus{Reader: r, Attached: on, Since: since, Cursor: l.Cursor(r), Pending: len(l.Pending(r))})
	}
	return out
}

type pageDir struct {
	path, dir string
	err       error
}

func (s *Server) pageDirs() ([]pageDir, error) {
	root := filepath.Join(s.home, "pages")
	dirs, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []pageDir
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		dir := filepath.Join(root, d.Name())
		b, err := os.ReadFile(filepath.Join(dir, "page.txt"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		out = append(out, pageDir{path: strings.TrimSuffix(string(b), "\n"), dir: dir, err: err})
	}
	return out, nil
}

func (s *Server) listPages() ([]PageStatus, error) {
	dirs, err := s.pageDirs()
	if err != nil {
		return nil, err
	}
	var out []PageStatus
	for _, d := range dirs {
		if d.err != nil {
			out = append(out, PageStatus{Path: d.dir, Error: d.err.Error()})
			continue
		}
		out = append(out, s.pageStatus(d.path, d.dir))
	}
	slices.SortFunc(out, func(a, b PageStatus) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}

func (s *Server) pageStatus(path, dir string) PageStatus {
	s.mu.Lock()
	l, open := s.pages[path]
	attached := maps.Clone(s.attached[path])
	s.mu.Unlock()
	if open {
		readers := s.status(path, l)
		slices.SortFunc(readers, func(a, b ReaderStatus) int { return strings.Compare(a.Reader, b.Reader) })
		return PageStatus{Path: path, Readers: readers, Ended: l.Ended() > 0}
	}
	cursors, pending, ended, err := eventlog.Summary(dir)
	if err != nil {
		return PageStatus{Path: path, Error: err.Error()}
	}
	names := map[string]bool{"agent": true}
	for r := range cursors {
		names[r] = true
	}
	for r := range attached {
		names[r] = true
	}
	var readers []ReaderStatus
	for r := range names {
		since, on := attached[r]
		readers = append(readers, ReaderStatus{Reader: r, Attached: on, Since: since, Cursor: cursors[r], Pending: pending(r)})
	}
	slices.SortFunc(readers, func(a, b ReaderStatus) int { return strings.Compare(a.Reader, b.Reader) })
	return PageStatus{Path: path, Readers: readers, Ended: ended > 0}
}
