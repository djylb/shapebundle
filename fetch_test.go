package shapebundle

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/zmuxio/zmux-go/shaping/bundle"

	"github.com/djylb/timeshim"
)

// server is a bundle endpoint for tests.
type server struct {
	t      *testing.T
	srv    *httptest.Server
	key    ed25519.PrivateKey
	mu     sync.Mutex
	status int
	body   func() string
	badSig bool
	hits   int
	got    []string // request bodies
}

func newServer(t *testing.T, body func() string) *server {
	t.Helper()
	s := &server{t: t, status: 200, body: body}
	_, s.key, _ = ed25519.GenerateKey(nil)
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.hits++
		rb, _ := io.ReadAll(r.Body)
		s.got = append(s.got, string(rb))
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if s.status != 200 {
			w.WriteHeader(s.status)
			return
		}
		b := []byte(s.body())
		sig := ed25519.Sign(s.key, b)
		if s.badSig {
			sig[0] ^= 1
		}
		w.Header().Set(SignatureHeader, hex.EncodeToString(sig))
		_, _ = w.Write(b)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *server) set(f func(*server)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(s)
}

func (s *server) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits
}

func (s *server) config(dir string) FetcherConfig {
	return FetcherConfig{
		URL:       s.srv.URL + "/any/path",
		Body:      []byte(`{"kind":"quic"}`),
		Token:     "tok",
		PublicKey: s.key.Public().(ed25519.PublicKey),
		CacheDir:  dir,
		Client:    s.srv.Client(),
	}
}

func ctxT(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestFetcherRefreshAndLoad(t *testing.T) {
	s := newServer(t, func() string { return bundleJSON("") })
	dir := filepath.Join(t.TempDir(), "cache")
	f, err := NewFetcher(s.config(dir))
	if err != nil {
		t.Fatal(err)
	}
	if _, loadErr := f.Load(); !errors.Is(loadErr, fs.ErrNotExist) {
		t.Fatalf("empty cache: %v", loadErr)
	}
	b, err := f.Refresh(ctxT(t))
	if err != nil {
		t.Fatal(err)
	}
	if f.Current() != b || s.got[0] != `{"kind":"quic"}` {
		t.Error("current or request body")
	}
	path := filepath.Join(dir, DefaultCacheName)
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Errorf("cache mode %v", st.Mode())
	}
	// A new Fetcher loads the cache without fetching.
	g, _ := NewFetcher(s.config(dir))
	lb, err := g.Load()
	if err != nil || string(lb.Raw()) != string(b.Raw()) || s.count() != 1 {
		t.Fatalf("load: %v", err)
	}

	// Failures keep the current and cached bundle.
	fail := map[string]func(*server){
		"status":    func(s *server) { s.status = 503 },
		"signature": func(s *server) { s.badSig = true },
		"invalid":   func(s *server) { s.body = func() string { return `{"version":2}` } },
		"too big": func(s *server) {
			s.body = func() string { return bundleJSON("") + string(make([]byte, bundle.DefaultMaxBytes)) }
		},
	}
	for name, set := range fail {
		var status int
		var badSig bool
		var body func() string
		s.set(func(s *server) { status, badSig, body = s.status, s.badSig, s.body })
		s.set(set)
		if _, err := f.Refresh(ctxT(t)); err == nil {
			t.Errorf("%s: no error", name)
		}
		if f.Current() != b {
			t.Errorf("%s: current replaced", name)
		}
		raw, _ := os.ReadFile(path)
		if string(raw) != string(b.Raw()) {
			t.Errorf("%s: cache replaced", name)
		}
		s.set(func(s *server) { s.status, s.badSig, s.body = status, badSig, body })
	}
	var se *StatusError
	s.set(func(s *server) { s.status = 503 })
	if _, err := f.Refresh(ctxT(t)); !errors.As(err, &se) || se.Code != 503 {
		t.Errorf("status error %v", err)
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 {
		t.Errorf("cache dir holds %d files", len(ents))
	}
}

func TestFetcherToken(t *testing.T) {
	s := newServer(t, func() string { return bundleJSON("") })
	c := s.config("")
	c.Token = "other"
	f, _ := NewFetcher(c)
	var se *StatusError
	if _, err := f.Refresh(ctxT(t)); !errors.As(err, &se) || se.Code != 401 {
		t.Errorf("wrong token: %v", err)
	}
	if _, err := f.Load(); !errors.Is(err, ErrNoBundle) {
		t.Errorf("no cache: %v", err)
	}
}

func TestFetcherConfig(t *testing.T) {
	bad := []FetcherConfig{
		{},
		{URL: "http://x", Body: []byte("{")},
		{URL: "http://x", PublicKey: make([]byte, 5)},
		{URL: "http://x", Jitter: -1},
		{URL: "http://x", RetryMin: time.Hour, RetryMax: time.Minute},
		{URL: "http://x", CacheName: "../x"},
		{URL: "http://x", CacheName: "a:b"},
		{URL: "http://x", CacheName: `a\b`},
	}
	for i, c := range bad {
		if _, err := NewFetcher(c); err == nil {
			t.Errorf("config %d accepted", i)
		}
	}
}

func TestFetcherContext(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-block:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(block)
	f, _ := NewFetcher(FetcherConfig{URL: srv.URL, Client: srv.Client(), Timeout: 50 * time.Millisecond})
	start := time.Now()
	if _, err := f.Refresh(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("timeout: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Error("timeout not applied")
	}
}

func TestVerify(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	body := []byte("body")
	sig := hex.EncodeToString(ed25519.Sign(priv, body))
	if err := Verify(pub, body, sig); err != nil {
		t.Fatal(err)
	}
	other, _, _ := ed25519.GenerateKey(nil)
	for name, err := range map[string]error{
		"other key":  Verify(other, body, sig),
		"changed":    Verify(pub, []byte("bodY"), sig),
		"none":       Verify(pub, body, ""),
		"short":      Verify(pub, body, sig[:10]),
		"not hex":    Verify(pub, body, "zz"+sig[2:]),
		"key length": Verify(pub[:5], body, sig),
	} {
		if err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if k, err := ParsePublicKey(hex.EncodeToString(pub)); err != nil || !k.Equal(pub) {
		t.Error("ParsePublicKey", err)
	}
	if _, err := ParsePublicKey("abcd"); err == nil {
		t.Error("short key accepted")
	}
}

// armClock is a fake clock that reports each timer armed through AfterFunc,
// so a test can wait for Run's reschedule instead of guessing from the
// pending timers.
type armClock struct {
	*timeshim.Fake
	armed chan struct{}
}

func (c *armClock) AfterFunc(d time.Duration, f func()) timeshim.Timer {
	t := c.Fake.AfterFunc(d, f)
	c.armed <- struct{}{}
	return t
}

// forget drops the arms reported so far.
func (c *armClock) forget() {
	for len(c.armed) > 0 {
		<-c.armed
	}
}

// waitArmed waits for a timer armed since forget.
func (c *armClock) waitArmed(t *testing.T) {
	t.Helper()
	select {
	case <-c.armed:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not reschedule")
	}
}

// TestFetcherRun drives Run with a fake clock: a fetch at once, then at
// each next_change, retries with backoff, and no timer left at the end.
func TestFetcherRun(t *testing.T) {
	clock := &armClock{Fake: timeshim.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)), armed: make(chan struct{}, 64)}
	s := newServer(t, func() string {
		return bundleJSON(clock.Now().Add(time.Hour).Format(time.RFC3339))
	})
	c := s.config(t.TempDir())
	c.Clock = clock
	c.Jitter = time.Minute
	c.RetryMin, c.RetryMax = 10*time.Second, 40*time.Second
	updates := make(chan *bundle.Bundle, 16)
	errs := make(chan error, 16)
	var f *Fetcher
	c.OnUpdate = func(b *bundle.Bundle) {
		_ = f.Status() // must not deadlock
		updates <- b
	}
	c.OnError = func(err error) { errs <- err }
	f, _ = NewFetcher(c)
	ctx, cancel := context.WithCancel(ctxT(t))
	done := make(chan error, 1)
	go func() { done <- f.Run(ctx) }()

	next := func() time.Time {
		t.Helper()
		if err := clock.WaitPending(ctxT(t), 1); err != nil {
			t.Fatal(err)
		}
		d := clock.Deadlines()
		if len(d) != 1 {
			t.Fatalf("%d timers", len(d))
		}
		if got := f.Status().Next; !got.Equal(d[0]) {
			t.Fatalf("Next %v, timer at %v", got, d[0])
		}
		return d[0]
	}
	recv := func(ch <-chan *bundle.Bundle) *bundle.Bundle {
		t.Helper()
		select {
		case b := <-ch:
			return b
		case <-time.After(10 * time.Second):
			t.Fatal("no update")
			return nil
		}
	}

	// No bundle: fetch within the jitter.
	at := next()
	if at.Sub(clock.Now()) >= time.Minute {
		t.Fatalf("first fetch at %v", at)
	}
	clock.AdvanceTo(at)
	b := recv(updates)

	// The next fetch is at next_change, plus up to the jitter.
	at = next()
	if at.Before(b.NextChange()) || !at.Before(b.NextChange().Add(time.Minute)) {
		t.Fatalf("fetch at %v, next_change %v", at, b.NextChange())
	}

	if st := f.Status(); !st.LastSuccess.Equal(clock.Now()) || st.LastError != nil || !st.LastErrorAt.IsZero() {
		t.Fatalf("status after success: %+v", st)
	}
	success := clock.Now()

	// Failures retry with backoff: [5, 10) s, then [10, 20) s.
	s.set(func(s *server) { s.status = 500 })
	clock.AdvanceTo(at)
	if err := <-errs; err != nil {
		t.Log(err)
	}
	if st := f.Status(); !st.LastSuccess.Equal(success) || st.LastError == nil || !st.LastErrorAt.Equal(clock.Now()) {
		t.Fatalf("status after failure: %+v", st)
	}
	for _, want := range []time.Duration{10 * time.Second, 20 * time.Second} {
		at = next()
		if d := at.Sub(clock.Now()); d < want/2 || d > want {
			t.Fatalf("retry after %v, want up to %v", d, want)
		}
		clock.AdvanceTo(at)
		if err := <-errs; err != nil {
			t.Log(err)
		}
	}
	s.set(func(s *server) { s.status = 200 })
	clock.AdvanceTo(next())
	recv(updates)
	if f.Current() == b {
		t.Error("not replaced")
	}
	if st := f.Status(); st.LastError != nil || !st.LastErrorAt.IsZero() || !st.LastSuccess.Equal(clock.Now()) {
		t.Errorf("status after recovery: %+v", st)
	}

	// A Load by the caller reschedules Run. Let Run settle on its timer
	// first, then wait for the timer that replaces it: until Run has taken
	// the signal, the old timer is still pending and then briefly none is.
	next()
	clock.forget()
	if _, err := f.Load(); err != nil {
		t.Fatal(err)
	}
	recv(updates)
	clock.waitArmed(t)
	next()

	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("Run: %v", err)
	}
	if n := clock.Pending(); n != 0 {
		t.Errorf("%d timers left", n)
	}
	if st := f.Status(); !st.Next.IsZero() {
		t.Errorf("Next %v after Run returned", st.Next)
	}
}

// TestFetcherRunPassedNextChange checks that a server answering with a
// passed next_change does not make Run fetch in a loop.
func TestFetcherRunPassedNextChange(t *testing.T) {
	clock := timeshim.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	s := newServer(t, func() string { return bundleJSON("2025-01-01T00:00:00Z") })
	c := s.config("")
	c.Clock = clock
	c.RetryMin = time.Minute
	updates := make(chan *bundle.Bundle, 4)
	c.OnUpdate = func(b *bundle.Bundle) { updates <- b }
	f, _ := NewFetcher(c)
	ctx, cancel := context.WithCancel(ctxT(t))
	done := make(chan error, 1)
	go func() { done <- f.Run(ctx) }()
	if err := clock.WaitPending(ctx, 1); err != nil {
		t.Fatal(err)
	}
	clock.Advance(0)
	<-updates
	if err := clock.WaitPending(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if d := clock.Deadlines()[0].Sub(clock.Now()); d != time.Minute {
		t.Errorf("next fetch after %v", d)
	}
	cancel()
	if err := <-done; err != nil {
		t.Log(err)
	}

	// MinInterval holds off an earlier next_change.
	c.MinInterval = 2 * time.Hour
	f, _ = NewFetcher(c)
	ctx, cancel = context.WithCancel(ctxT(t))
	defer cancel()
	go func() { done <- f.Run(ctx) }()
	if err := clock.WaitPending(ctx, 1); err != nil {
		t.Fatal(err)
	}
	clock.Advance(0)
	<-updates
	if err := clock.WaitPending(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if d := clock.Deadlines()[0].Sub(clock.Now()); d != 2*time.Hour {
		t.Errorf("next fetch after %v, want MinInterval", d)
	}
	cancel()
	if err := <-done; err != nil {
		t.Log(err)
	}
}

// TestFetcherStatus checks what Refresh and Load record in Status.
func TestFetcherStatus(t *testing.T) {
	clock := timeshim.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	s := newServer(t, func() string { return bundleJSON("") })
	c := s.config(t.TempDir())
	c.Clock = clock
	f, _ := NewFetcher(c)
	if st := f.Status(); st != (Status{}) {
		t.Fatalf("initial status %+v", st)
	}
	if _, err := f.Refresh(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	ok := clock.Now()

	clock.Advance(time.Minute)
	s.set(func(s *server) { s.status = 503 })
	if _, err := f.Refresh(ctxT(t)); err == nil {
		t.Fatal("Refresh succeeded on 503")
	}
	var se *StatusError
	st := f.Status()
	if !st.LastSuccess.Equal(ok) || !errors.As(st.LastError, &se) || se.Code != 503 || !st.LastErrorAt.Equal(clock.Now()) {
		t.Fatalf("status after failure: %+v", st)
	}

	// A Refresh ended by its context and a Load leave it.
	ctx, cancel := context.WithCancel(ctxT(t))
	cancel()
	if _, err := f.Refresh(ctx); err == nil {
		t.Fatal("Refresh with a done context succeeded")
	}
	if _, err := f.Load(); err != nil {
		t.Fatal(err)
	}
	if got := f.Status(); got != st {
		t.Fatalf("status %+v, want %+v", got, st)
	}

	clock.Advance(time.Minute)
	s.set(func(s *server) { s.status = 200 })
	if _, err := f.Refresh(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	if st := f.Status(); !st.LastSuccess.Equal(clock.Now()) || st.LastError != nil || !st.LastErrorAt.IsZero() || !st.Next.IsZero() {
		t.Fatalf("status after recovery: %+v", st)
	}
}
