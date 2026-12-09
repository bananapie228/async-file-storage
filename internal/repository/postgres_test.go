package repository_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"testing"

	"async-file-storage/internal/domain"
	"async-file-storage/internal/repository"

	_ "github.com/lib/pq"
)

// testDB is one test's private schema in the database at TEST_DB_URL.
type testDB struct {
	repo *repository.PostgresRepository
	raw  *sql.DB // same schema, for setting up and checking rows the repository API cannot
	dsn  string
}

// newTestDB opens the repository in a fresh schema that is dropped after the test, so tests
// never see each other's rows or the app's own tables.
func newTestDB(t *testing.T) *testDB {
	t.Helper()
	base := os.Getenv("TEST_DB_URL")
	if base == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("TEST_DB_URL is not set in CI: the Postgres tests would silently skip")
		}
		t.Skip("set TEST_DB_URL to run the Postgres tests (see CLAUDE.md)")
	}

	admin, err := sql.Open("postgres", base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })

	b := make([]byte, 6)
	_, _ = rand.Read(b)
	schema := "test_" + hex.EncodeToString(b)
	// Created before the repository opens: with search_path naming a missing schema its
	// CREATE TABLE fails, rather than landing somewhere else.
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec("DROP SCHEMA " + schema + " CASCADE") })

	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema) // only this schema, not public
	u.RawQuery = q.Encode()
	dsn := u.String()

	repo, err := repository.NewPostgresRepository(dsn)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })

	var where sql.NullString
	if err := admin.QueryRow("SELECT to_regclass($1)::text", schema+".files").Scan(&where); err != nil || !where.Valid {
		t.Fatalf("files table not created in the test schema (err %v): isolation is broken, stop before touching real data", err)
	}
	return &testDB{repo: repo, raw: raw, dsn: dsn}
}

func (d *testDB) files(t *testing.T, requestID int) []domain.FileInfo {
	t.Helper()
	_, files, err := d.repo.GetRequestStatus(context.Background(), requestID)
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func (d *testDB) status(t *testing.T, requestID int) domain.Status {
	t.Helper()
	req, _, err := d.repo.GetRequestStatus(context.Background(), requestID)
	if err != nil {
		t.Fatal(err)
	}
	return req.Status
}

func TestSchemaSetup_IsRepeatableAndNormalizesEmptyErrors(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	id, err := db.repo.CreateRequest(ctx, []string{"https://example.com/a"})
	if err != nil {
		t.Fatal(err)
	}
	// Before NULL meant "no error", successful files stored ''.
	if _, err := db.raw.Exec("UPDATE files SET data = 'x', error_msg = '' WHERE request_id = $1", id); err != nil {
		t.Fatal(err)
	}

	if _, err := repository.NewPostgresRepository(db.dsn); err != nil {
		t.Fatalf("second startup on an existing schema: %v", err)
	}

	if f := db.files(t, id)[0]; f.Error != nil {
		t.Fatalf("error_msg '' survived startup as %q, want NULL", *f.Error)
	}
	var idx sql.NullString
	if err := db.raw.QueryRow("SELECT to_regclass('files_request_id_idx')::text").Scan(&idx); err != nil || !idx.Valid {
		t.Fatalf("files_request_id_idx missing (err %v)", err)
	}
}

func TestCreateRequest_StoresOnePendingRowPerURL(t *testing.T) {
	db := newTestDB(t)
	urls := []string{"https://example.com/a", "https://example.com/b", "https://example.com/a"}

	id, err := db.repo.CreateRequest(context.Background(), urls)
	if err != nil {
		t.Fatal(err)
	}

	if s := db.status(t, id); s != domain.StatusProcess {
		t.Fatalf("status: got %q, want PROCESS", s)
	}
	files := db.files(t, id)
	if len(files) != len(urls) {
		t.Fatalf("got %d file rows, want one per submitted URL (%d), duplicates included", len(files), len(urls))
	}
	for i, f := range files {
		if f.URL != urls[i] || f.RequestID != id || f.Downloaded || f.Error != nil {
			t.Errorf("file %d: got %+v, want pending %s", i, f, urls[i])
		}
	}
}

func TestGetRequestStatus_ListsFilesInSubmitOrder(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	urls := []string{"https://example.com/a", "https://example.com/b", "https://example.com/c"}
	id, err := db.repo.CreateRequest(ctx, urls)
	if err != nil {
		t.Fatal(err)
	}
	// An UPDATE writes a new row version at the end of the table, so without ORDER BY
	// finished files would move behind pending ones.
	for _, u := range urls[:2] {
		if err := db.repo.UpdateFileStatus(ctx, id, u, []byte("x"), nil); err != nil {
			t.Fatal(err)
		}
	}

	// Read without the index, as the planner may do on a larger table: an index scan happens
	// to return rows in insert order and would hide a missing ORDER BY.
	u, _ := url.Parse(db.dsn)
	q := u.Query()
	q.Set("enable_indexscan", "off")
	q.Set("enable_bitmapscan", "off")
	u.RawQuery = q.Encode()
	heapOrder, err := repository.NewPostgresRepository(u.String())
	if err != nil {
		t.Fatal(err)
	}
	_, files, err := heapOrder.GetRequestStatus(ctx, id)
	if err != nil {
		t.Fatal(err)
	}

	for i, f := range files {
		if f.URL != urls[i] {
			t.Fatalf("file %d: got %s, want %s: files must come back in the order submitted", i, f.URL, urls[i])
		}
	}
}

func TestUpdateFileStatus_StoresDataErrorsAndEmptyBodies(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	const ok, empty, failed, pending = "https://example.com/ok", "https://example.com/empty", "https://example.com/failed", "https://example.com/pending"
	id, err := db.repo.CreateRequest(ctx, []string{ok, empty, failed, pending, ok})
	if err != nil {
		t.Fatal(err)
	}

	for _, w := range []struct {
		url  string
		data []byte
		err  error
	}{
		{ok, []byte("hello"), nil},
		{empty, []byte{}, nil}, // a real, empty file
		{failed, nil, errors.New("TIMEOUT")},
	} {
		if err := db.repo.UpdateFileStatus(ctx, id, w.url, w.data, w.err); err != nil {
			t.Fatal(err)
		}
	}

	byURL := map[string][]domain.FileInfo{}
	for _, f := range db.files(t, id) {
		byURL[f.URL] = append(byURL[f.URL], f)
	}
	if fs := byURL[ok]; len(fs) != 2 || !fs[0].Downloaded || !fs[1].Downloaded || fs[0].Error != nil || fs[1].Error != nil {
		t.Errorf("ok (submitted twice): got %+v, want both rows downloaded with no error", fs)
	}
	if f := byURL[empty][0]; !f.Downloaded || f.Error != nil {
		t.Errorf("empty file: got %+v, want downloaded: an empty body is stored as empty bytea, not NULL", f)
	}
	if f := byURL[failed][0]; f.Downloaded || f.Error == nil || *f.Error != "TIMEOUT" {
		t.Errorf("failed file: got %+v, want error TIMEOUT and not downloaded", f)
	}
	if f := byURL[pending][0]; f.Downloaded || f.Error != nil {
		t.Errorf("pending file: got %+v, want neither data nor error", f)
	}

	got, err := db.repo.GetFile(ctx, id, byURL[ok][0].ID)
	if err != nil || string(got.Data) != "hello" || !got.Downloaded {
		t.Errorf("GetFile ok: got %+v, %v, want data \"hello\"", got, err)
	}
	got, err = db.repo.GetFile(ctx, id, byURL[empty][0].ID)
	if err != nil || len(got.Data) != 0 || !got.Downloaded {
		t.Errorf("GetFile empty: got %+v, %v, want downloaded with 0 bytes", got, err)
	}
}

func TestGetters_UnknownIDsAreNotFound(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	first, err := db.repo.CreateRequest(ctx, []string{"https://example.com/a"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := db.repo.CreateRequest(ctx, []string{"https://example.com/b"})
	if err != nil {
		t.Fatal(err)
	}
	fileOfFirst := db.files(t, first)[0].ID

	if _, _, err := db.repo.GetRequestStatus(ctx, second+100); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("unknown request: got %v, want ErrNotFound", err)
	}
	if _, err := db.repo.GetFile(ctx, first, fileOfFirst+100); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("unknown file: got %v, want ErrNotFound", err)
	}
	if _, err := db.repo.GetFile(ctx, second, fileOfFirst); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("file asked for under another request: got %v, want ErrNotFound", err)
	}
}

func TestFailProcessingRequest_LeavesFinishedRequestsAlone(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	done, err := db.repo.CreateRequest(ctx, []string{"https://example.com/a"})
	if err != nil {
		t.Fatal(err)
	}
	processing, err := db.repo.CreateRequest(ctx, []string{"https://example.com/b"})
	if err != nil {
		t.Fatal(err)
	}
	// Its workflow started despite the start call failing, and already finished.
	if err := db.repo.UpdateRequestStatus(ctx, done, domain.StatusDone); err != nil {
		t.Fatal(err)
	}

	for _, id := range []int{done, processing} {
		if err := db.repo.FailProcessingRequest(ctx, id); err != nil {
			t.Fatal(err)
		}
	}

	if s := db.status(t, done); s != domain.StatusDone {
		t.Errorf("finished request: got %q, want DONE kept", s)
	}
	if s := db.status(t, processing); s != domain.StatusError {
		t.Errorf("processing request: got %q, want ERROR", s)
	}
}
