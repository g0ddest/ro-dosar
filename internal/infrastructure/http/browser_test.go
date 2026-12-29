package http

import (
	"bytes"
	"context"
	"errors"
	"net"
	nethttp "net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"ro-dosar/internal/domain"
)

// chromeChildren counts live Chrome root processes spawned by this test binary.
func chromeChildren(t *testing.T) int {
	t.Helper()
	out, err := exec.Command("ps", "-axo", "ppid=,stat=,command=").Output()
	if err != nil {
		t.Fatalf("ps: %v", err)
	}
	self := strconv.Itoa(os.Getpid())
	n := 0
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) > 2 && f[0] == self && !strings.HasPrefix(f[1], "Z") &&
			strings.Contains(strings.ToLower(line), "chrom") {
			n++
		}
	}
	return n
}

// A failed initialization must not leave its Chrome process running: activity
// retries would otherwise pile up browsers until new ones cannot start.
func TestBrowserClient_FailedInitDoesNotLeakChrome(t *testing.T) {
	requireChrome(t)

	// Reserve a port and close it so navigation fails with connection refused.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	url := "http://" + l.Addr().String() + "/"
	_ = l.Close()

	b := NewBrowserClient(time.Minute)
	defer b.Close()

	for i := 0; i < 3; i++ {
		_, _, err := b.FetchPage(context.Background(), url)
		if err == nil {
			t.Fatal("expected navigation to a closed port to fail")
		}
		if !strings.Contains(err.Error(), "ERR_CONNECTION_REFUSED") {
			t.Fatalf("unexpected error: %v", err)
		}
	}

	if n := chromeChildren(t); n != 0 {
		t.Fatalf("%d Chrome processes still running after failed initializations", n)
	}
}

func requireChrome(t *testing.T) {
	t.Helper()
	for _, name := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "chrome"} {
		if _, err := exec.LookPath(name); err == nil {
			return
		}
	}
	if _, err := os.Stat("/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"); err == nil {
		return
	}
	t.Skip("Chrome is not installed")
}

// A server that accepts connections but never answers must not hold the browser
// past the caller's deadline, otherwise every later activity blocks behind it.
func TestBrowserClient_HungPageHonorsDeadline(t *testing.T) {
	requireChrome(t)

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	b := NewBrowserClient(time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, _, err := b.FetchPage(ctx, "http://"+l.Addr().String()+"/")
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected an error from a server that never answers")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("FetchPage is still blocked long after its context deadline")
	}

	if n := chromeChildren(t); n != 0 {
		t.Fatalf("%d Chrome processes still running after a hung page", n)
	}
}

func TestBrowserClient_FetchPDFIsConditional(t *testing.T) {
	requireChrome(t)

	const etag = `"v1"`
	pdf := []byte("%PDF-1.4 test")
	srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<a href="/a.pdf">a</a>`))
		case "/a.pdf":
			w.Header().Set("ETag", etag)
			if r.Header.Get("If-None-Match") == etag {
				w.WriteHeader(nethttp.StatusNotModified)
				return
			}
			_, _ = w.Write(pdf)
		default:
			nethttp.NotFound(w, r)
		}
	}))
	defer srv.Close()

	b := NewBrowserClient(time.Minute)
	defer b.Close()
	ctx := context.Background()
	if _, _, err := b.FetchPage(ctx, srv.URL+"/"); err != nil {
		t.Fatal(err)
	}

	for _, known := range []string{"", `"old"`} {
		got, err := b.FetchPDF(ctx, srv.URL+"/a.pdf", known)
		if err != nil {
			t.Fatal(err)
		}
		if got.NotModified || got.ETag != etag || !bytes.Equal(got.Content, pdf) {
			t.Errorf("known etag %q: unexpected result %+v", known, got)
		}
	}

	got, err := b.FetchPDF(ctx, srv.URL+"/a.pdf", etag)
	if err != nil {
		t.Fatal(err)
	}
	if !got.NotModified || len(got.Content) != 0 {
		t.Errorf("expected not modified, got %+v", got)
	}

	if _, err := b.FetchPDF(ctx, srv.URL+"/missing.pdf", ""); !errors.Is(err, domain.ErrRemoteFileNotFound) {
		t.Errorf("expected ErrRemoteFileNotFound, got %v", err)
	}
}
