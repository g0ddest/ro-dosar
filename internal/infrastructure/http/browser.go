package http

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/chromedp"

	"ro-dosar/internal/domain"
)

// BrowserClient uses headless Chrome to fetch pages with JavaScript protection
type BrowserClient struct {
	timeout     time.Duration
	allocCtx    context.Context
	allocCancel context.CancelFunc
	taskCtx     context.Context
	taskCancel  context.CancelFunc
	initialized bool
	mu          sync.Mutex
}

// NewBrowserClient creates a new browser-based client
func NewBrowserClient(timeout time.Duration) *BrowserClient {
	return &BrowserClient{
		timeout: timeout,
	}
}

// initBrowserLocked initializes the browser without locking (must be called with lock held)
func (b *BrowserClient) initBrowserLocked(ctx context.Context, url string) error {
	// The caller may have spent its whole deadline waiting for the lock
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.initialized {
		return nil
	}

	// Create Chrome options
	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.Flag("headless", true),
		chromedp.Flag("disable-gpu", true),
		chromedp.Flag("no-sandbox", true),
		chromedp.Flag("disable-dev-shm-usage", true),
		chromedp.Flag("disable-extensions", true),
		chromedp.UserAgent("Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"),
	)

	b.allocCtx, b.allocCancel = chromedp.NewExecAllocator(context.Background(), opts...)
	b.taskCtx, b.taskCancel = chromedp.NewContext(b.allocCtx)

	// Start the browser on the long-lived context: chromedp ties the browser's
	// lifetime to the context of the first Run
	if err := chromedp.Run(b.taskCtx); err != nil {
		b.resetLocked()
		return fmt.Errorf("failed to initialize browser: %w", err)
	}

	// Navigate to the base URL to solve the JS challenge
	opCtx, cancel := b.operationContext(ctx, b.timeout)
	defer cancel()
	err := chromedp.Run(opCtx,
		chromedp.Navigate(url),
		chromedp.Sleep(10*time.Second),
	)
	if err != nil {
		b.resetLocked()
		return fmt.Errorf("failed to initialize browser: %w", err)
	}

	b.initialized = true
	return nil
}

// operationContext derives a context for one browser operation, bounded by
// timeout and by the caller's cancellation
func (b *BrowserClient) operationContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	opCtx, cancel := context.WithTimeout(b.taskCtx, timeout)
	stop := context.AfterFunc(ctx, cancel)
	return opCtx, func() {
		stop()
		cancel()
	}
}

// Close closes the browser session
func (b *BrowserClient) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.resetLocked()
}

// resetLocked terminates the browser process so the next call starts a fresh
// one (must be called with lock held)
func (b *BrowserClient) resetLocked() {
	if b.taskCancel != nil {
		b.taskCancel()
	}
	if b.allocCancel != nil {
		b.allocCancel()
	}
	b.taskCancel, b.allocCancel = nil, nil
	b.initialized = false
}

// FetchPage fetches an HTML page, waiting until a PDF link is visible
func (b *BrowserClient) FetchPage(ctx context.Context, url string) ([]byte, string, error) {
	return b.fetchPage(ctx, url, chromedp.WaitVisible("a[href$='.pdf']", chromedp.ByQuery))
}

// FetchPageDOM fetches an HTML page, waiting only until a PDF link is present
// in the DOM — some listing pages keep their links inside collapsed sections
// that never become visible
func (b *BrowserClient) FetchPageDOM(ctx context.Context, url string) ([]byte, string, error) {
	return b.fetchPage(ctx, url, chromedp.WaitReady("a[href$='.pdf']", chromedp.ByQuery))
}

// fetchPage fetches an HTML page using headless Chrome, blocking on wait
// before capturing the page's outer HTML
func (b *BrowserClient) fetchPage(ctx context.Context, url string, wait chromedp.Action) ([]byte, string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if err := b.initBrowserLocked(ctx, url); err != nil {
		return nil, "", err
	}

	// Create a context with 1 minute timeout for waiting PDF links
	timeoutCtx, cancel := b.operationContext(ctx, 1*time.Minute)
	defer cancel()

	var html string
	err := chromedp.Run(timeoutCtx,
		chromedp.Navigate(url),
		wait,
		chromedp.OuterHTML("html", &html),
	)
	if err != nil {
		b.resetLocked()
		return nil, "", fmt.Errorf("failed to fetch page (timeout waiting for PDF links): %w", err)
	}

	hash := sha256.Sum256([]byte(html))
	return []byte(html), hex.EncodeToString(hash[:]), nil
}

// PDFResult is the outcome of a PDF fetch
type PDFResult struct {
	Content     []byte
	ETag        string
	NotModified bool // the server confirmed knownETag is current; Content is empty
}

// FetchPDF fetches a PDF file using the browser's established session. With a
// non-empty knownETag the request is conditional, so an unchanged file is not
// downloaded again.
func (b *BrowserClient) FetchPDF(ctx context.Context, url, knownETag string) (*PDFResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if err := b.initBrowserLocked(ctx, url); err != nil {
		return nil, err
	}

	etagJS, err := json.Marshal(knownETag)
	if err != nil {
		return nil, fmt.Errorf("failed to encode etag: %w", err)
	}

	// Use a unique variable name to avoid collisions (though we now have a lock)
	resultVar := fmt.Sprintf("_pdfResult_%d", time.Now().UnixNano())

	script := fmt.Sprintf(`
		(async function() {
			try {
				const etag = %s;
				const response = await fetch('%s', {
					cache: 'no-store',
					headers: etag ? {'If-None-Match': etag} : {},
				});
				if (etag && response.status === 304) {
					window['%s'] = 'NOT_MODIFIED';
					return;
				}
				if (!response.ok) {
					window['%s'] = 'ERROR:HTTP ' + response.status;
					return;
				}
				const blob = await response.blob();
				const reader = new FileReader();
				reader.onloadend = () => {
					window['%s'] = (response.headers.get('ETag') || '') + '\n' + reader.result.split(',')[1];
				};
				reader.onerror = () => {
					window['%s'] = 'ERROR:FileReader error';
				};
				reader.readAsDataURL(blob);
			} catch(e) {
				window['%s'] = 'ERROR:' + e.toString();
			}
		})()
	`, etagJS, url, resultVar, resultVar, resultVar, resultVar, resultVar)

	// Execute fetch and wait for result variable to be set
	var raw string
	var ready bool
	opCtx, cancel := b.operationContext(ctx, b.timeout)
	defer cancel()
	err = chromedp.Run(opCtx,
		chromedp.Evaluate(fmt.Sprintf("window['%s'] = null", resultVar), nil),
		chromedp.Evaluate(script, nil),
		// Wait for the variable to be non-null, ignore the boolean result
		chromedp.Poll(fmt.Sprintf("window['%s'] !== null", resultVar), &ready, chromedp.WithPollingInterval(100*time.Millisecond)),
		// Now fetch the actual string value
		chromedp.Evaluate(fmt.Sprintf("window['%s']", resultVar), &raw),
	)
	if err != nil {
		b.resetLocked()
		return nil, fmt.Errorf("failed to fetch PDF: %w", err)
	}

	// Clean up global variable
	_ = chromedp.Run(opCtx, chromedp.Evaluate(fmt.Sprintf("delete window['%s']", resultVar), nil))

	if raw == "NOT_MODIFIED" {
		return &PDFResult{ETag: knownETag, NotModified: true}, nil
	}

	if errMsg, failed := strings.CutPrefix(raw, "ERROR:"); failed {
		// Check for HTTP 404 specifically
		if strings.Contains(errMsg, "HTTP 404") {
			return nil, domain.ErrRemoteFileNotFound
		}
		return nil, fmt.Errorf("fetch error: %s", errMsg)
	}

	etag, base64Data, ok := strings.Cut(raw, "\n")
	if !ok || base64Data == "" {
		return nil, fmt.Errorf("no PDF data received")
	}

	// Decode base64
	data, err := base64.StdEncoding.DecodeString(base64Data)
	if err != nil {
		return nil, fmt.Errorf("failed to decode PDF data: %w", err)
	}

	return &PDFResult{Content: data, ETag: etag}, nil
}

// FetchPageWithHash fetches page and returns content with hash
func (b *BrowserClient) FetchPageWithHash(ctx context.Context, url string) ([]byte, string, error) {
	return b.FetchPage(ctx, url)
}
