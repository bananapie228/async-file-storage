package repository

import (
	"async-file-storage/internal/domain"
	"context"
	"database/sql"
	"errors" // Добавили для проверки ошибок
	"fmt"
	"time"

	_ "github.com/lib/pq"
)

type PostgresRepository struct {
	db *sql.DB
}

// creates a new instance of the repository.
func NewPostgresRepository(dsn string) (*PostgresRepository, error) {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open db: %w", err)
	}

	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed to ping db: %w", err)
	}

	_, err = db.Exec(`
    CREATE TABLE IF NOT EXISTS requests (
        id SERIAL PRIMARY KEY,
        status TEXT NOT NULL,
        created_at TIMESTAMP NOT NULL
    );
`)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed to create requests table: %w", err)
	}

	_, err = db.Exec(`
       CREATE TABLE IF NOT EXISTS files (
          id SERIAL PRIMARY KEY,
          request_id INTEGER REFERENCES requests(id),
          url TEXT NOT NULL,
          data BYTEA, 
          error_msg TEXT
       );
    `)

	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed to create files table: %w", err)
	}

	// Every file write and status read filters by request_id. Not (request_id, url): Postgres
	// refuses index entries over ~2.7 KB, and URLs have no length limit.
	if _, err = db.Exec(`CREATE INDEX IF NOT EXISTS files_request_id_idx ON files(request_id)`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed to create files index: %w", err)
	}

	// Rows written before NULL meant "no error" stored '' for successful files.
	if _, err = db.Exec(`UPDATE files SET error_msg = NULL WHERE error_msg = ''`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed to normalize files.error_msg: %w", err)
	}
	return &PostgresRepository{db: db}, nil
}

// creates a new download request and its file entries.
func (r *PostgresRepository) CreateRequest(ctx context.Context, urls []string) (id int, err error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
			return
		}
		err = tx.Commit()
	}()

	err = tx.QueryRowContext(ctx,
		"INSERT INTO requests(status, created_at) VALUES ($1, $2) RETURNING id",
		domain.StatusProcess, time.Now(),
	).Scan(&id)

	if err != nil {
		return 0, fmt.Errorf("failed to insert: %w", err)
	}

	query := "INSERT INTO files (request_id, url) VALUES ($1, $2)"
	for _, url := range urls {
		_, err = tx.ExecContext(ctx, query, id, url)
		if err != nil {
			return 0, fmt.Errorf("failed to insert files: %w", err)
		}
	}

	return id, nil
}

// UpdateRequestStatus changes the status of a specific request.
func (r *PostgresRepository) UpdateRequestStatus(ctx context.Context, id int, status domain.Status) error {
	_, err := r.db.ExecContext(ctx,
		"UPDATE requests SET status = $1 WHERE id = $2",
		status, id)
	return err
}

// FailProcessingRequest sets the request to ERROR unless it has already left PROCESS.
func (r *PostgresRepository) FailProcessingRequest(ctx context.Context, id int) error {
	_, err := r.db.ExecContext(ctx,
		"UPDATE requests SET status = $1 WHERE id = $2 AND status = $3",
		domain.StatusError, id, domain.StatusProcess)
	return err
}

// UpdateFileStatus saves file data or records an error message.
func (r *PostgresRepository) UpdateFileStatus(ctx context.Context, requestID int, url string, data []byte, downloadErr error) error {
	var errMsg *string // NULL means the file has no error
	if downloadErr != nil {
		msg := downloadErr.Error()
		errMsg = &msg
	}

	// lib/pq stores a nil []byte as empty bytea, which would mark a failed file downloaded;
	// pass an untyped nil for NULL. A real empty body is a non-nil empty slice.
	var dataArg any
	if data != nil {
		dataArg = data
	}

	_, err := r.db.ExecContext(ctx,
		"UPDATE files SET data = $1, error_msg = $2 WHERE request_id = $3 AND url = $4",
		dataArg, errMsg, requestID, url)
	return err
}

// GetRequestStatus returns the request and its files' metadata, never their content
// (Downloaded is a NULL check on data, which does not read it).
func (r *PostgresRepository) GetRequestStatus(ctx context.Context, id int) (*domain.DownloadRequest, []domain.FileInfo, error) {
	req := &domain.DownloadRequest{}
	// Поправил WHEERE -> WHERE
	err := r.db.QueryRowContext(ctx,
		"SELECT id, status, created_at FROM requests WHERE id = $1", id,
	).Scan(&req.ID, &req.Status, &req.CreatedAt)

	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, domain.ErrNotFound
		}
		return nil, nil, err
	}

	rows, err := r.db.QueryContext(ctx,
		"SELECT id, request_id, url, error_msg, data IS NOT NULL FROM files WHERE request_id = $1 ORDER BY id", id,
	)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()

	var files []domain.FileInfo
	for rows.Next() {
		var f domain.FileInfo
		if err := rows.Scan(&f.ID, &f.RequestID, &f.URL, &f.Error, &f.Downloaded); err != nil {
			return nil, nil, err
		}
		files = append(files, f)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	return req, files, nil
}

// GetFile returns a file by request and file id.
func (r *PostgresRepository) GetFile(ctx context.Context, requestID int, fileID int) (*domain.FileEntry, error) {
	var f domain.FileEntry
	err := r.db.QueryRowContext(ctx,
		"SELECT id, request_id, url, data, error_msg, data IS NOT NULL FROM files WHERE request_id = $1 AND id = $2",
		requestID, fileID,
	).Scan(&f.ID, &f.RequestID, &f.URL, &f.Data, &f.Error, &f.Downloaded)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, domain.ErrNotFound
		}
		return nil, err
	}

	return &f, nil
}
