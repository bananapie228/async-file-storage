package httptransport_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"async-file-storage/internal/domain"
	httptransport "async-file-storage/internal/transport/http"
	"async-file-storage/internal/usecase"
)

// fakeRepo serves one canned request and file; anything else is not found.
type fakeRepo struct {
	createdURLs []string
	createErr   error
	req         *domain.DownloadRequest
	files       []domain.FileInfo
	file        *domain.FileEntry
}

func (r *fakeRepo) CreateRequest(_ context.Context, urls []string) (int, error) {
	r.createdURLs = urls
	return 7, r.createErr
}

func (r *fakeRepo) GetRequestStatus(_ context.Context, id int) (*domain.DownloadRequest, []domain.FileInfo, error) {
	if r.req == nil || r.req.ID != id {
		return nil, nil, domain.ErrNotFound
	}
	return r.req, r.files, nil
}

func (r *fakeRepo) GetFile(_ context.Context, requestID, fileID int) (*domain.FileEntry, error) {
	if r.file == nil || r.file.RequestID != requestID || r.file.ID != fileID {
		return nil, domain.ErrNotFound
	}
	return r.file, nil
}

func (r *fakeRepo) FailProcessingRequest(context.Context, int) error { return nil }

type fakeDownloader struct{ timeout time.Duration }

func (d *fakeDownloader) StartDownload(_ context.Context, _ int, _ []string, timeout time.Duration) error {
	d.timeout = timeout
	return nil
}

func serve(t *testing.T, repo *fakeRepo, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	h := httptransport.NewHandler(usecase.NewService(repo, &fakeDownloader{}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec
}

// expect checks the status code and the exact body (JSON bodies end in a newline).
func expect(t *testing.T, rec *httptest.ResponseRecorder, status int, body string) {
	t.Helper()
	if rec.Code != status || strings.TrimSpace(rec.Body.String()) != body {
		t.Errorf("got %d %s, want %d %s", rec.Code, strings.TrimSpace(rec.Body.String()), status, body)
	}
}

// expectCode checks only the status and error code, for messages built from wrapped errors.
func expectCode(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if rec.Code != status || !strings.Contains(rec.Body.String(), `"code":"`+code+`"`) {
		t.Errorf("got %d %s, want %d with code %s", rec.Code, strings.TrimSpace(rec.Body.String()), status, code)
	}
}

func TestRoutes_UnknownPathAndWrongMethod(t *testing.T) {
	expect(t, serve(t, &fakeRepo{}, "GET", "/nope", ""), 404, `{"error":{"code":"NOT_FOUND","message":"route not found"}}`)
	for _, c := range []struct{ method, path string }{
		{"GET", "/downloads"},
		{"DELETE", "/downloads/1"},
		{"POST", "/downloads/1/files/2"},
	} {
		expect(t, serve(t, &fakeRepo{}, c.method, c.path, ""), 405, `{"error":{"code":"METHOD_NOT_ALLOWED","message":"method not allowed"}}`)
	}
}

func TestCreate_StartsDownloadAndReturnsID(t *testing.T) {
	repo, downloader := &fakeRepo{}, &fakeDownloader{}
	h := httptransport.NewHandler(usecase.NewService(repo, downloader))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/downloads",
		strings.NewReader(`{"files":[{"url":"https://example.com/a"},{"url":"https://example.com/b"}],"timeout":"90s"}`)))

	expect(t, rec, 200, `{"id":7,"status":"PROCESS"}`)
	if len(repo.createdURLs) != 2 || repo.createdURLs[1] != "https://example.com/b" {
		t.Errorf("stored URLs %q, want both submitted URLs in order", repo.createdURLs)
	}
	if downloader.timeout != 90*time.Second {
		t.Errorf("download started with timeout %v, want 90s", downloader.timeout)
	}
}

func TestCreate_RejectsBadBodies(t *testing.T) {
	// The first JSON value itself must exceed 1 MiB: a small object followed by padding decodes fine.
	huge := `{"files":[` + strings.Repeat(`{"url":"https://example.com/a"},`, 40000)
	cases := []struct {
		name, body string
		status     int
		code       string
	}{
		{"not JSON", `{"files":`, 400, "INVALID_JSON"},
		{"bad timeout", `{"files":[{"url":"https://example.com/a"}],"timeout":"soon"}`, 400, "INVALID_TIMEOUT"},
		{"no files", `{"files":[],"timeout":"30s"}`, 400, "INVALID_INPUT"},
		{"non-http URL", `{"files":[{"url":"file:///etc/passwd"}],"timeout":"30s"}`, 400, "INVALID_INPUT"},
		{"body over 1 MiB", huge, 413, "REQUEST_TOO_LARGE"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			expectCode(t, serve(t, &fakeRepo{}, "POST", "/downloads", c.body), c.status, c.code)
		})
	}
}

func TestCreate_InternalErrorDoesNotLeakDetails(t *testing.T) {
	repo := &fakeRepo{createErr: errors.New("pq: password authentication failed for user secret")}

	rec := serve(t, repo, "POST", "/downloads", `{"files":[{"url":"https://example.com/a"}],"timeout":"30s"}`)

	expect(t, rec, 500, `{"error":{"code":"INTERNAL_ERROR","message":"internal error"}}`)
}

func TestGetRequest_ShowsEachFileByState(t *testing.T) {
	timeout := "TIMEOUT"
	repo := &fakeRepo{
		req: &domain.DownloadRequest{ID: 7, Status: domain.StatusProcess},
		files: []domain.FileInfo{
			{ID: 1, URL: "https://example.com/done", Downloaded: true},
			{ID: 2, URL: "https://example.com/pending"},
			{ID: 3, URL: "https://example.com/failed", Error: &timeout},
		},
	}

	expect(t, serve(t, repo, "GET", "/downloads/7", ""), 200,
		`{"id":7,"status":"PROCESS","files":[`+
			`{"url":"https://example.com/done","file_id":1},`+
			`{"url":"https://example.com/pending"},`+
			`{"url":"https://example.com/failed","error":{"code":"TIMEOUT"}}]}`)
	expectCode(t, serve(t, repo, "GET", "/downloads/8", ""), 404, "NOT_FOUND")
	expect(t, serve(t, repo, "GET", "/downloads/abc", ""), 400, `{"error":{"code":"INVALID_ID","message":"invalid id"}}`)
}

func TestGetFile_ReturnsBytesOrErrorBody(t *testing.T) {
	timeout := "TIMEOUT"
	file := func(info domain.FileInfo, data []byte) *fakeRepo {
		info.ID, info.RequestID = 2, 7
		return &fakeRepo{file: &domain.FileEntry{FileInfo: info, Data: data}}
	}

	rec := serve(t, file(domain.FileInfo{Downloaded: true}, []byte("hello")), "GET", "/downloads/7/files/2", "")
	if rec.Code != 200 || rec.Body.String() != "hello" || rec.Header().Get("Content-Type") != "application/octet-stream" {
		t.Errorf("downloaded file: got %d %q (%s), want 200 \"hello\" as application/octet-stream", rec.Code, rec.Body.String(), rec.Header().Get("Content-Type"))
	}
	// Contract: a file that is not available is HTTP 200 with an error body, not a 4xx.
	expect(t, serve(t, file(domain.FileInfo{Error: &timeout}, nil), "GET", "/downloads/7/files/2", ""), 200,
		`{"error":{"code":"TIMEOUT","message":"file not available"}}`)
	expect(t, serve(t, file(domain.FileInfo{}, nil), "GET", "/downloads/7/files/2", ""), 200,
		`{"error":{"code":"NOT_READY","message":"file is not downloaded yet"}}`)
	expectCode(t, serve(t, file(domain.FileInfo{Downloaded: true}, nil), "GET", "/downloads/7/files/3", ""), 404, "NOT_FOUND")
	expect(t, serve(t, &fakeRepo{}, "GET", "/downloads/7/files/x", ""), 400, `{"error":{"code":"INVALID_ID","message":"invalid file id"}}`)
}

func TestMiddleware_RequestIDAndRecovery(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(httptransport.RequestIDFromContext(r.Context())))
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("X-Request-ID", "abc-123")
	httptransport.RequestID(ok).ServeHTTP(rec, req)
	if rec.Header().Get("X-Request-ID") != "abc-123" || rec.Body.String() != "abc-123" {
		t.Errorf("given ID: got header %q, context %q, want abc-123 in both", rec.Header().Get("X-Request-ID"), rec.Body.String())
	}

	rec = httptest.NewRecorder()
	httptransport.RequestID(ok).ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if id := rec.Header().Get("X-Request-ID"); id == "" || rec.Body.String() != id {
		t.Errorf("no ID sent: got header %q, context %q, want a generated ID in both", id, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	panics := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") })
	httptransport.Recovery(panics).ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != 500 {
		t.Errorf("panic: got %d, want 500", rec.Code)
	}
}
