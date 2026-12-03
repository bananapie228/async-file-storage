package temporal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"async-file-storage/internal/domain"
)

// maxParallelDownloads caps concurrent HTTP downloads per request.
const maxParallelDownloads = 3

type Activities struct {
	repo domain.Storage
}

func NewActivities(repo domain.Storage) *Activities {
	return &Activities{repo: repo}
}

// DownloadFilesActivity downloads urls in parallel and saves each result to the DB.
// The timeout covers the whole batch: files not finished by then are marked TIMEOUT.
func (a *Activities) DownloadFilesActivity(ctx context.Context, requestID int, urls []string, timeout time.Duration) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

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

	// ctx may be past its deadline, so the final writes get their own.
	statusCtx, cancelStatus := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelStatus()

	if ctx.Err() != nil {
		for i, url := range urls {
			if !saved[i] {
				_ = a.repo.UpdateFileStatus(statusCtx, requestID, url, nil, errors.New("TIMEOUT"))
			}
		}
	}

	if err := a.repo.UpdateRequestStatus(statusCtx, requestID, domain.StatusDone); err != nil {
		return nil, fmt.Errorf("update request status: %w", err)
	}
	return results, nil
}

// downloadOne downloads one url and saves the outcome. It reports whether the outcome
// was saved, and a result message for a successful download.
func (a *Activities) downloadOne(ctx context.Context, requestID int, url string) (saved bool, result string) {
	// select may pick a free slot even after the deadline
	if ctx.Err() != nil {
		return false, ""
	}

	fmt.Printf("downloading: %s\n", url)

	data, downloadErr := downloadHelper(ctx, url)
	if downloadErr != nil {
		downloadErr = mapDownloadError(downloadErr)
	}

	if err := a.repo.UpdateFileStatus(ctx, requestID, url, data, downloadErr); err != nil {
		fmt.Printf("db update error: %v\n", err)
		return false, ""
	}
	if downloadErr != nil {
		return true, ""
	}
	return true, fmt.Sprintf("File %s processed successfully", url)
}

// actual HTTP request to get the file bytes
func downloadHelper(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)

	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)

	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}

	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}
	return io.ReadAll(resp.Body)

}

func mapDownloadError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return errors.New("TIMEOUT")
	}
	return errors.New("DOWNLOAD_FAILED")
}
