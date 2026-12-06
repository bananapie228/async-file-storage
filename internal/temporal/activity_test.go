package temporal_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"async-file-storage/internal/domain"
	"async-file-storage/internal/temporal"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/testsuite"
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

	saveDelay    time.Duration  // each file write takes this long, like a slow DB
	failSaves    map[string]int // url -> how many of its next writes fail
	rejectStatus domain.Status  // request status the DB refuses to write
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
	if status == s.rejectStatus {
		return errors.New("connection refused")
	}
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

	results, err := newActivities(store).DownloadFilesActivity(context.Background(), 1, []string{okURL, failURL}, 5*time.Second)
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

	_, err := newActivities(store).DownloadFilesActivity(context.Background(), 1, urls, 200*time.Millisecond)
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

// newActivities uses a plain HTTP client: test servers listen on loopback, which the
// worker's guarded client refuses.
func newActivities(store domain.Storage) *temporal.Activities {
	return temporal.NewActivities(store, &http.Client{Timeout: 30 * time.Second})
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

	_, err := newActivities(store).DownloadFilesActivity(context.Background(), 1, []string{url}, 50*time.Millisecond)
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

	_, err := newActivities(store).DownloadFilesActivity(context.Background(), 1, []string{url}, 5*time.Second)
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

	_, err := newActivities(store).DownloadFilesActivity(context.Background(), 1, []string{url}, 5*time.Second)
	if err == nil {
		t.Fatal("got nil error, want one so Temporal retries the activity")
	}
	if store.requestStatus == domain.StatusDone {
		t.Fatal("request marked DONE while a file is neither saved nor marked failed")
	}
}

func TestDownloadFiles_BodyOverMaxSizeIsTooLarge(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chunk := make([]byte, 1<<20)
		for sent := 0; sent <= temporal.MaxFileSize; sent += len(chunk) { // no Content-Length: chunked
			if _, err := w.Write(chunk); err != nil {
				return // client stopped reading
			}
		}
	}))
	defer srv.Close()
	store := newFakeStorage()

	_, err := newActivities(store).DownloadFilesActivity(context.Background(), 1, []string{srv.URL}, 30*time.Second)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if f, _ := store.file(srv.URL); f.err != "TOO_LARGE" || f.data != nil {
		t.Fatalf("got err %q and %d bytes, want TOO_LARGE and nothing stored", f.err, len(f.data))
	}
}

func TestDownloadFiles_DeclaredLengthOverMaxSizeIsRejectedUpFront(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(temporal.MaxFileSize+1))
		// sends no body: only an up-front check on the declared length sees TOO_LARGE
	}))
	defer srv.Close()
	store := newFakeStorage()

	_, err := newActivities(store).DownloadFilesActivity(context.Background(), 1, []string{srv.URL}, 5*time.Second)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if f, _ := store.file(srv.URL); f.err != "TOO_LARGE" {
		t.Fatalf("got err %q, want TOO_LARGE", f.err)
	}
}

func TestDownloadFiles_BodyOfExactlyMaxSizeIsKept(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(make([]byte, temporal.MaxFileSize))
	}))
	defer srv.Close()
	store := newFakeStorage()

	_, err := newActivities(store).DownloadFilesActivity(context.Background(), 1, []string{srv.URL}, 30*time.Second)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if f, _ := store.file(srv.URL); f.err != "" || len(f.data) != temporal.MaxFileSize {
		t.Fatalf("got err %q and %d bytes, want the full %d bytes", f.err, len(f.data), temporal.MaxFileSize)
	}
}

func TestDownloadFiles_DuplicateURLIsDownloadedOnce(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			_, _ = w.Write([]byte("hello"))
			return
		}
		// A second fetch of the same URL fails late, after the first one was saved.
		time.Sleep(100 * time.Millisecond)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	store := newFakeStorage()

	_, err := newActivities(store).DownloadFilesActivity(context.Background(), 1, []string{srv.URL, srv.URL}, 5*time.Second)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if f, _ := store.file(srv.URL); f.err != "" || string(f.data) != "hello" {
		t.Fatalf("got data %q err %q, want the successful \"hello\" (rows are matched by URL, so a second fetch overwrites both)", f.data, f.err)
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("fetched the URL %d times, want once", n)
	}
}

func TestDownloadFiles_GuardedClientRefusesInternalAddresses(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("internal secret"))
	}))
	defer srv.Close()
	store := newFakeStorage()

	acts := temporal.NewActivities(store, temporal.NewHTTPClient())
	_, err := acts.DownloadFilesActivity(context.Background(), 1, []string{srv.URL}, 5*time.Second)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if f, _ := store.file(srv.URL); f.err != "BLOCKED_URL" || f.data != nil {
		t.Fatalf("got err %q and %d bytes, want BLOCKED_URL and nothing stored", f.err, len(f.data))
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("internal server was reached %d times, want 0", n)
	}
}

func TestDownloadFiles_HeartbeatsWhileDownloading(t *testing.T) {
	defer temporal.SetHeartbeatInterval(20 * time.Millisecond)()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond) // a slow download, well past the heartbeat interval
		_, _ = w.Write([]byte("hello"))
	}))
	defer srv.Close()

	var heartbeats atomic.Int32
	var env testsuite.WorkflowTestSuite
	actEnv := env.NewTestActivityEnvironment()
	actEnv.SetOnActivityHeartbeatListener(func(*activity.Info, converter.EncodedValues) { heartbeats.Add(1) })
	acts := newActivities(newFakeStorage())
	actEnv.RegisterActivity(acts)

	if _, err := actEnv.ExecuteActivity(acts.DownloadFilesActivity, 1, []string{srv.URL}, 5*time.Second); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Without heartbeats Temporal notices a crashed worker only when StartToCloseTimeout runs out.
	// The test environment lets through one heartbeat per 30s whatever the options, so expect one.
	if n := heartbeats.Load(); n < 1 {
		t.Fatalf("got no heartbeats during a 300ms download, want the activity to heartbeat while it waits")
	}
}

func TestDownloadFiles_AbandonedAttemptWritesNoOutcome(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done() // still downloading when the attempt is abandoned
	}))
	defer srv.Close()
	store := newFakeStorage()
	// Temporal cancels the activity context when it has given up on this attempt (heartbeat
	// timeout) and retries elsewhere; this attempt's outcome must not overwrite the retry's.
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)

	_, err := newActivities(store).DownloadFilesActivity(ctx, 1, []string{srv.URL}, 5*time.Second)

	if err == nil {
		t.Fatal("got nil error, want the cancellation returned")
	}
	if f, ok := store.file(srv.URL); ok {
		t.Fatalf("file written as %+v, want nothing: the retry owns the outcome", f)
	}
	if store.requestStatus == domain.StatusDone {
		t.Fatal("request marked DONE by an abandoned attempt while the retry is still running")
	}
}
