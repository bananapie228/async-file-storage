package temporal_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"async-file-storage/internal/domain"
	"async-file-storage/internal/temporal"
)

type savedFile struct {
	data []byte
	err  string
}

// fakeStorage records what the activity writes; safe for concurrent use.
type fakeStorage struct {
	mu            sync.Mutex
	files         map[string]savedFile
	requestStatus domain.Status

	saveDelay time.Duration  // each file write takes this long, like a slow DB
	failSaves map[string]int // url -> how many of its next writes fail
}

func newFakeStorage() *fakeStorage {
	return &fakeStorage{files: map[string]savedFile{}, failSaves: map[string]int{}}
}

func (s *fakeStorage) CreateRequest(context.Context, []string) (int, error) { return 0, nil }

func (s *fakeStorage) GetRequestStatus(context.Context, int) (*domain.DownloadRequest, []domain.FileInfo, error) {
	return nil, nil, nil
}

func (s *fakeStorage) UpdateRequestStatus(ctx context.Context, id int, status domain.Status) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requestStatus = status
	return nil
}

func (s *fakeStorage) UpdateFileStatus(ctx context.Context, requestID int, url string, data []byte, downloadErr error) error {
	time.Sleep(s.saveDelay)
	// Mirror the real DB: a write on an expired context fails.
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failSaves[url] > 0 {
		s.failSaves[url]--
		return errors.New("connection reset by peer")
	}
	f := savedFile{data: data}
	if downloadErr != nil {
		f.err = downloadErr.Error()
	}
	s.files[url] = f
	return nil
}

func (s *fakeStorage) file(url string) (savedFile, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.files[url]
	return f, ok
}

func TestDownloadFiles_SavesSuccessAndFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ok" {
			_, _ = w.Write([]byte("hello"))
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	store := newFakeStorage()
	okURL, failURL := srv.URL+"/ok", srv.URL+"/fail"

	results, err := temporal.NewActivities(store).DownloadFilesActivity(context.Background(), 1, []string{okURL, failURL}, 5*time.Second)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if f, _ := store.file(okURL); f.err != "" || string(f.data) != "hello" {
		t.Fatalf("ok file: got data %q err %q, want data \"hello\" and no error", f.data, f.err)
	}
	if f, _ := store.file(failURL); f.err != "DOWNLOAD_FAILED" {
		t.Fatalf("failing file: got err %q, want DOWNLOAD_FAILED", f.err)
	}
	if store.requestStatus != domain.StatusDone {
		t.Fatalf("request status: got %q, want DONE", store.requestStatus)
	}
	if len(results) != 2 || results[0] == "" || results[1] != "" {
		t.Fatalf("results: got %q, want a message only for the successful file", results)
	}
}

func TestDownloadFiles_TimeoutMarksUnfinishedAndStartsNoMore(t *testing.T) {
	var started atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started.Add(1)
		<-r.Context().Done() // hang until the client gives up
	}))
	defer srv.Close()

	urls := make([]string, 6) // more than the 3 parallel slots
	for i := range urls {
		urls[i] = srv.URL + "/slow/" + string(rune('a'+i))
	}
	store := newFakeStorage()

	_, err := temporal.NewActivities(store).DownloadFilesActivity(context.Background(), 1, urls, 200*time.Millisecond)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	for _, u := range urls {
		if f, ok := store.file(u); !ok || f.err != "TIMEOUT" {
			t.Fatalf("%s: got %+v (saved=%v), want TIMEOUT", u, f, ok)
		}
	}
	if n := started.Load(); n > 3 {
		t.Fatalf("started %d downloads, want at most 3: none should start after the deadline", n)
	}
	if store.requestStatus != domain.StatusDone {
		t.Fatalf("request status: got %q, want DONE", store.requestStatus)
	}
}

func okServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("hello"))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestDownloadFiles_FinishedDownloadIsKeptWhenSaveCrossesDeadline(t *testing.T) {
	url := okServer(t).URL + "/ok"
	store := newFakeStorage()
	store.saveDelay = 150 * time.Millisecond // the body arrives in time, the write ends past the deadline

	_, err := temporal.NewActivities(store).DownloadFilesActivity(context.Background(), 1, []string{url}, 50*time.Millisecond)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if f, _ := store.file(url); f.err != "" || string(f.data) != "hello" {
		t.Fatalf("got data %q err %q, want the downloaded \"hello\" kept, not TIMEOUT", f.data, f.err)
	}
}

func TestDownloadFiles_FailedSaveIsMarkedFailedNotLeftPending(t *testing.T) {
	url := okServer(t).URL + "/ok"
	store := newFakeStorage()
	store.failSaves[url] = 1 // the first write fails without any timeout

	_, err := temporal.NewActivities(store).DownloadFilesActivity(context.Background(), 1, []string{url}, 5*time.Second)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if f, ok := store.file(url); !ok || f.err != "DOWNLOAD_FAILED" {
		t.Fatalf("got %+v (saved=%v), want DOWNLOAD_FAILED so a DONE request has no pending files", f, ok)
	}
	if store.requestStatus != domain.StatusDone {
		t.Fatalf("request status: got %q, want DONE", store.requestStatus)
	}
}

func TestDownloadFiles_UnmarkableFileFailsActivityInsteadOfDone(t *testing.T) {
	url := okServer(t).URL + "/ok"
	store := newFakeStorage()
	store.failSaves[url] = 100 // the DB keeps rejecting this file

	_, err := temporal.NewActivities(store).DownloadFilesActivity(context.Background(), 1, []string{url}, 5*time.Second)
	if err == nil {
		t.Fatal("got nil error, want one so Temporal retries the activity")
	}
	if store.requestStatus == domain.StatusDone {
		t.Fatal("request marked DONE while a file is neither saved nor marked failed")
	}
}
