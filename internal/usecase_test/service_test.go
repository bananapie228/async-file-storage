package usecase_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"async-file-storage/internal/domain"
	"async-file-storage/internal/usecase"
)

type mockRepo struct {
	createRequestFunc func(ctx context.Context, urls []string) (int, error)
	getRequestFunc    func(ctx context.Context, id int) error
	getFileFunc       func(ctx context.Context, requestID int, fileID int) error
	files             []domain.FileInfo // returned by GetRequestStatus
	file              *domain.FileEntry // returned by GetFile when set
	failed            bool              // set by FailProcessingRequest
}

func (m *mockRepo) FailProcessingRequest(ctx context.Context, id int) error {
	// Mirror the real DB: a write on a canceled context fails.
	if err := ctx.Err(); err != nil {
		return err
	}
	m.failed = true
	return nil
}

func (m *mockRepo) CreateRequest(ctx context.Context, urls []string) (int, error) {
	return m.createRequestFunc(ctx, urls)
}

func (m *mockRepo) GetRequestStatus(ctx context.Context, id int) (*domain.DownloadRequest, []domain.FileInfo, error) {
	if m.getRequestFunc != nil {
		if err := m.getRequestFunc(ctx, id); err != nil {
			return nil, nil, err
		}
	}
	return &domain.DownloadRequest{ID: id}, m.files, nil
}

func (m *mockRepo) GetFile(ctx context.Context, requestID int, fileID int) (*domain.FileEntry, error) {
	if m.getFileFunc != nil {
		if err := m.getFileFunc(ctx, requestID, fileID); err != nil {
			return nil, err
		}
	}
	if m.file != nil {
		return m.file, nil
	}
	return &domain.FileEntry{FileInfo: domain.FileInfo{ID: fileID, RequestID: requestID}}, nil
}

type mockDownloader struct {
	startFunc func(ctx context.Context, requestID int, urls []string, timeout time.Duration) error
}

func (m *mockDownloader) StartDownload(ctx context.Context, requestID int, urls []string, timeout time.Duration) error {
	return m.startFunc(ctx, requestID, urls, timeout)
}

func TestServiceCreateRequest_Success(t *testing.T) {
	repo := &mockRepo{}
	downloader := &mockDownloader{}

	expectedURLs := []string{"https://example.com/a", "https://example.com/b"}
	expectedTimeout := 30 * time.Second

	repo.createRequestFunc = func(ctx context.Context, urls []string) (int, error) {
		if !reflect.DeepEqual(urls, expectedURLs) {
			return 0, errors.New("unexpected urls")
		}
		return 42, nil
	}
	downloader.startFunc = func(ctx context.Context, requestID int, urls []string, timeout time.Duration) error {
		if requestID != 42 {
			return errors.New("unexpected request id")
		}
		if !reflect.DeepEqual(urls, expectedURLs) {
			return errors.New("unexpected urls")
		}
		if timeout != expectedTimeout {
			return errors.New("unexpected timeout")
		}
		return nil
	}

	svc := usecase.NewService(repo, downloader)
	out, err := svc.CreateRequest(context.Background(), usecase.CreateRequestInput{
		URLs:    expectedURLs,
		Timeout: expectedTimeout,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.ID != 42 {
		t.Fatalf("expected id 42, got %d", out.ID)
	}
	if out.Status != domain.StatusProcess {
		t.Fatalf("expected status PROCESS, got %s", out.Status)
	}
}

func TestServiceCreateRequest_InvalidInput(t *testing.T) {
	repo := &mockRepo{createRequestFunc: func(ctx context.Context, urls []string) (int, error) {
		return 0, errors.New("should not be called")
	}}
	downloader := &mockDownloader{startFunc: func(ctx context.Context, requestID int, urls []string, timeout time.Duration) error {
		return errors.New("should not be called")
	}}

	svc := usecase.NewService(repo, downloader)
	_, err := svc.CreateRequest(context.Background(), usecase.CreateRequestInput{
		URLs:    nil,
		Timeout: 10 * time.Second,
	})
	if !errors.Is(err, domain.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput, got %v", err)
	}
}

func TestServiceGetRequest_FileIDOnlyForDownloadedFiles(t *testing.T) {
	failed := "DOWNLOAD_FAILED"
	repo := &mockRepo{files: []domain.FileInfo{
		{ID: 1, URL: "https://example.com/done", Downloaded: true},
		{ID: 2, URL: "https://example.com/pending"},
		{ID: 3, URL: "https://example.com/failed", Error: &failed},
	}}

	out, err := usecase.NewService(repo, &mockDownloader{}).GetRequest(context.Background(), 7)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	done, pending, fail := out.Files[0], out.Files[1], out.Files[2]
	if done.FileID != 1 || done.ErrorCode != nil {
		t.Fatalf("downloaded file: got %+v, want file id 1 and no error", done)
	}
	if pending.FileID != 0 || pending.ErrorCode != nil {
		t.Fatalf("pending file: got %+v, want neither file id nor error", pending)
	}
	if fail.FileID != 0 || fail.ErrorCode == nil || *fail.ErrorCode != "DOWNLOAD_FAILED" {
		t.Fatalf("failed file: got %+v, want error DOWNLOAD_FAILED and no file id", fail)
	}
}

func TestServiceGetFile_PendingFileIsNotReady(t *testing.T) {
	repo := &mockRepo{file: &domain.FileEntry{FileInfo: domain.FileInfo{ID: 2, RequestID: 7}}}

	_, err := usecase.NewService(repo, &mockDownloader{}).GetFile(context.Background(), 7, 2)

	var bErr usecase.BusinessError
	if !errors.As(err, &bErr) || bErr.Code != "NOT_READY" {
		t.Fatalf("got %v, want BusinessError NOT_READY", err)
	}
}

func TestServiceGetFile_DownloadedEmptyFileReturnsData(t *testing.T) {
	repo := &mockRepo{file: &domain.FileEntry{
		FileInfo: domain.FileInfo{ID: 1, RequestID: 7, Downloaded: true},
		Data:     []byte{},
	}}

	out, err := usecase.NewService(repo, &mockDownloader{}).GetFile(context.Background(), 7, 1)
	if err != nil {
		t.Fatalf("an empty downloaded file is still a file: got %v", err)
	}
	if len(out.Data) != 0 {
		t.Fatalf("got %d bytes, want 0", len(out.Data))
	}
}

func TestServiceCreateRequest_RejectsNonHTTPURLs(t *testing.T) {
	repo := &mockRepo{createRequestFunc: func(ctx context.Context, urls []string) (int, error) {
		return 0, errors.New("should not be called")
	}}
	svc := usecase.NewService(repo, &mockDownloader{})

	for _, u := range []string{"file:///etc/passwd", "ftp://example.com/a", "gopher://example.com", "localhost:8080/x", "http://", "not a url"} {
		_, err := svc.CreateRequest(context.Background(), usecase.CreateRequestInput{
			URLs:    []string{"https://example.com/ok", u},
			Timeout: 10 * time.Second,
		})
		if !errors.Is(err, domain.ErrInvalidInput) {
			t.Errorf("%q: got %v, want ErrInvalidInput", u, err)
		}
	}
}

func TestServiceCreateRequest_Limits(t *testing.T) {
	urls := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("https://example.com/%d", i)
		}
		return out
	}
	cases := []struct {
		name    string
		urls    []string
		timeout time.Duration
		ok      bool
	}{
		{"max URLs", urls(usecase.MaxURLsPerRequest), time.Minute, true},
		{"one URL too many", urls(usecase.MaxURLsPerRequest + 1), time.Minute, false},
		{"max timeout", urls(1), usecase.MaxTimeout, true},
		{"timeout too long", urls(1), usecase.MaxTimeout + time.Second, false},
	}
	for _, c := range cases {
		created := false
		repo := &mockRepo{createRequestFunc: func(ctx context.Context, urls []string) (int, error) {
			created = true
			return 1, nil
		}}
		downloader := &mockDownloader{startFunc: func(context.Context, int, []string, time.Duration) error { return nil }}

		_, err := usecase.NewService(repo, downloader).CreateRequest(context.Background(), usecase.CreateRequestInput{URLs: c.urls, Timeout: c.timeout})

		if c.ok && (err != nil || !created) {
			t.Errorf("%s: got err %v (created=%v), want accepted", c.name, err, created)
		}
		if !c.ok && (!errors.Is(err, domain.ErrInvalidInput) || created) {
			t.Errorf("%s: got err %v (created=%v), want ErrInvalidInput before creating anything", c.name, err, created)
		}
	}
}

func TestServiceCreateRequest_FailedStartMarksRequestError(t *testing.T) {
	repo := &mockRepo{createRequestFunc: func(context.Context, []string) (int, error) { return 42, nil }}
	downloader := &mockDownloader{startFunc: func(context.Context, int, []string, time.Duration) error {
		return errors.New("temporal unavailable")
	}}
	// The client already went away: the request must still not be left PROCESS.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := usecase.NewService(repo, downloader).CreateRequest(ctx, usecase.CreateRequestInput{
		URLs:    []string{"https://example.com/a"},
		Timeout: time.Minute,
	})

	if err == nil {
		t.Fatal("got nil error, want the start failure reported")
	}
	if !repo.failed {
		t.Fatal("request not marked ERROR: no workflow will ever finish it")
	}
}
