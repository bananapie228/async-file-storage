package temporal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"syscall"
	"time"

	"async-file-storage/internal/domain"

	"go.temporal.io/sdk/activity"
)

// maxParallelDownloads caps concurrent HTTP downloads per request.
const maxParallelDownloads = 3

// MaxFileSize caps one download: the whole body is held in memory and stored as one BYTEA,
// and up to maxParallelDownloads of them run at once. Larger files fail with TOO_LARGE.
const MaxFileSize = 50 << 20 // 50 MiB

// saveTimeout bounds each DB write; writes are not tied to the batch deadline.
const saveTimeout = 10 * time.Second

// heartbeatInterval is how often DownloadFilesActivity tells Temporal it is alive; it must stay
// well under the workflow's HeartbeatTimeout. A var so tests can shorten it.
var heartbeatInterval = 10 * time.Second

type Activities struct {
	repo   domain.Storage
	client *http.Client
}

// NewActivities builds the activities. The worker passes NewHTTPClient(); tests may pass a
// plain client to reach servers on loopback.
func NewActivities(repo domain.Storage, client *http.Client) *Activities {
	return &Activities{repo: repo, client: client}
}

// NewHTTPClient returns the client used for downloads. It only connects to public addresses,
// so a submitted URL cannot make the worker reach internal services (SSRF). The check runs on
// the IP actually dialed, so DNS tricks and redirects to internal hosts are refused too.
func NewHTTPClient() *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, Control: refuseNonPublic}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil // with a proxy the dialer would check the proxy, not the target
	transport.DialContext = dialer.DialContext
	// A server that never starts answering frees its download slot. No overall client Timeout:
	// a slow but progressing download may run until the request's own timeout.
	transport.ResponseHeaderTimeout = 30 * time.Second
	return &http.Client{Transport: transport}
}

var (
	errBlockedAddress  = errors.New("address is not public")
	sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10") // carrier-grade NAT; some clouds put metadata here
)

// refuseNonPublic is a net.Dialer Control hook: it runs after DNS resolution, just before connecting.
func refuseNonPublic(network, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("%w: %s", errBlockedAddress, address)
	}
	ip := ap.Addr().Unmap()
	// IsGlobalUnicast is false for loopback, link-local (incl. 169.254.169.254), multicast and unspecified.
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || sharedAddressSpace.Contains(ip) {
		return fmt.Errorf("%w: %s", errBlockedAddress, ip)
	}
	return nil
}

// DownloadFilesActivity downloads urls in parallel and saves each result to the DB.
// The timeout covers the whole batch: files not finished by then are marked TIMEOUT.
func (a *Activities) DownloadFilesActivity(ctx context.Context, requestID int, urls []string, timeout time.Duration) ([]string, error) {
	// Heartbeats let Temporal notice a crashed worker within HeartbeatTimeout, not StartToCloseTimeout.
	// They use the activity's own ctx, so they continue through the final writes after the deadline.
	stopHeartbeats := make(chan struct{})
	defer close(stopHeartbeats)
	if activity.IsActivity(ctx) { // false when called directly, as most tests do
		ticker := time.NewTicker(heartbeatInterval)
		go func(ctx context.Context) { // a parameter: ctx is reassigned to the batch deadline below
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					activity.RecordHeartbeat(ctx)
				case <-stopHeartbeats:
					return
				}
			}
		}(ctx)
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Rows are matched by (request_id, url), so duplicates of a URL share one download and
	// one result; fetching it twice would let the later outcome overwrite both rows.
	urls = distinct(urls)

	var (
		wg      sync.WaitGroup
		sem     = make(chan struct{}, maxParallelDownloads)
		results = make([]string, len(urls))
		// Each goroutine writes only its own index and we read after wg.Wait, so no mutex is needed.
		saved = make([]bool, len(urls))
	)

loop:
	for i, url := range urls {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			break loop // deadline hit while waiting for a slot: start nothing more
		}

		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			saved[i], results[i] = a.downloadOne(ctx, requestID, url)
		}()
	}
	wg.Wait()

	// Canceled, not past the deadline: only Temporal cancels ctx before we return (cancel is
	// deferred), and it does so once it gave up on this attempt and retries it elsewhere.
	// Any outcome written now could overwrite the retry's, so write none.
	if errors.Is(ctx.Err(), context.Canceled) {
		return nil, fmt.Errorf("attempt abandoned: %w", ctx.Err())
	}

	// ctx may be past its deadline, so the final writes get their own.
	statusCtx, cancelStatus := context.WithTimeout(context.Background(), saveTimeout)
	defer cancelStatus()

	// Every file must end saved or failed before the request is DONE: a file never
	// started ran out of time, a file whose save failed is marked failed.
	unsavedErr := errors.New("DOWNLOAD_FAILED")
	if ctx.Err() != nil {
		unsavedErr = errors.New("TIMEOUT")
	}
	for i, url := range urls {
		if saved[i] {
			continue
		}
		if err := a.repo.UpdateFileStatus(statusCtx, requestID, url, nil, unsavedErr); err != nil {
			// Not DONE: failing the activity lets Temporal retry the whole batch.
			return nil, fmt.Errorf("mark %s as %v: %w", url, unsavedErr, err)
		}
	}

	if err := a.repo.UpdateRequestStatus(statusCtx, requestID, domain.StatusDone); err != nil {
		return nil, fmt.Errorf("update request status: %w", err)
	}
	return results, nil
}

// distinct returns urls without repeats, in their original order.
func distinct(urls []string) []string {
	seen := make(map[string]bool, len(urls))
	out := make([]string, 0, len(urls))
	for _, u := range urls {
		if !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	return out
}

// MarkRequestFailedActivity sets the request to ERROR after DownloadFilesActivity gave up.
func (a *Activities) MarkRequestFailedActivity(ctx context.Context, requestID int) error {
	return a.repo.UpdateRequestStatus(ctx, requestID, domain.StatusError)
}

// downloadOne downloads one url and saves the outcome. It reports whether the outcome
// was saved, and a result message for a successful download.
func (a *Activities) downloadOne(ctx context.Context, requestID int, url string) (saved bool, result string) {
	// select may pick a free slot even after the deadline
	if ctx.Err() != nil {
		return false, ""
	}

	fmt.Printf("downloading: %s\n", url)

	data, downloadErr := downloadHelper(ctx, a.client, url)
	if downloadErr != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return false, "" // attempt abandoned (see DownloadFilesActivity): leave the row to the retry
		}
		downloadErr = mapDownloadError(downloadErr)
	}

	// A download that finished before the deadline is kept even if the write ends after it.
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
	defer cancel()
	if err := a.repo.UpdateFileStatus(saveCtx, requestID, url, data, downloadErr); err != nil {
		fmt.Printf("db update error: %v\n", err)
		return false, ""
	}
	if downloadErr != nil {
		return true, ""
	}
	return true, fmt.Sprintf("File %s processed successfully", url)
}

// actual HTTP request to get the file bytes
func downloadHelper(ctx context.Context, client *http.Client, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)

	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	resp, err := client.Do(req)

	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}

	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}
	if resp.ContentLength > MaxFileSize { // -1 when unknown
		return nil, errTooLarge
	}

	// Read one byte past the cap to tell "exactly MaxFileSize" from "more".
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxFileSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxFileSize {
		return nil, errTooLarge
	}
	return data, nil
}

var errTooLarge = errors.New("file exceeds MaxFileSize")

func mapDownloadError(err error) error {
	if errors.Is(err, errTooLarge) {
		return errors.New("TOO_LARGE")
	}
	if errors.Is(err, errBlockedAddress) {
		return errors.New("BLOCKED_URL")
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return errors.New("TIMEOUT")
	}
	return errors.New("DOWNLOAD_FAILED")
}
