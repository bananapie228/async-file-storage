package usecase

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"time"

	"async-file-storage/internal/domain"
)

// Limits on one download request, so a single client cannot tie up the worker.
const (
	MaxURLsPerRequest = 100
	MaxTimeout        = time.Hour

	markFailedTimeout = 10 * time.Second
)

type Service struct {
	repo       Repository
	downloader Downloader
}

func NewService(repo Repository, downloader Downloader) *Service {
	return &Service{repo: repo, downloader: downloader}
}

func (s *Service) CreateRequest(ctx context.Context, input CreateRequestInput) (CreateRequestOutput, error) {
	if len(input.URLs) == 0 || len(input.URLs) > MaxURLsPerRequest ||
		input.Timeout <= 0 || input.Timeout > MaxTimeout {
		return CreateRequestOutput{}, domain.ErrInvalidInput
	}
	for _, raw := range input.URLs {
		if !isHTTPURL(raw) {
			return CreateRequestOutput{}, domain.ErrInvalidInput
		}
	}

	requestID, err := s.repo.CreateRequest(ctx, input.URLs)
	if err != nil {
		return CreateRequestOutput{}, fmt.Errorf("create request: %w", err)
	}

	if err := s.downloader.StartDownload(ctx, requestID, input.URLs, input.Timeout); err != nil {
		// No workflow will finish this request, so it must not stay PROCESS. The client may
		// have gone away (ctx canceled), and the row must be marked anyway. Only while PROCESS:
		// the start may have reached Temporal despite the error, and its workflow may be DONE already.
		markCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), markFailedTimeout)
		defer cancel()
		markErr := s.repo.FailProcessingRequest(markCtx, requestID)
		return CreateRequestOutput{}, errors.Join(fmt.Errorf("start download: %w", err), markErr)
	}

	return CreateRequestOutput{ID: requestID, Status: domain.StatusProcess}, nil
}

func (s *Service) GetRequest(ctx context.Context, id int) (GetRequestOutput, error) {
	if id <= 0 {
		return GetRequestOutput{}, domain.ErrInvalidInput
	}

	req, files, err := s.repo.GetRequestStatus(ctx, id)
	if err != nil {
		return GetRequestOutput{}, fmt.Errorf("get request: %w", err)
	}

	out := GetRequestOutput{ID: req.ID, Status: req.Status}
	out.Files = make([]FileStatus, 0, len(files))
	for _, f := range files {
		status := FileStatus{URL: f.URL, ErrorCode: f.Error}
		if f.Error == nil && f.Downloaded {
			status.FileID = f.ID
		}
		out.Files = append(out.Files, status)
	}
	return out, nil
}

func (s *Service) GetFile(ctx context.Context, requestID int, fileID int) (GetFileOutput, error) {
	if requestID <= 0 || fileID <= 0 {
		return GetFileOutput{}, domain.ErrInvalidInput
	}

	file, err := s.repo.GetFile(ctx, requestID, fileID)
	if err != nil {
		return GetFileOutput{}, fmt.Errorf("get file: %w", err)
	}
	if file.Error != nil {
		return GetFileOutput{}, BusinessError{Code: *file.Error, Msg: "file not available"}
	}
	if !file.Downloaded {
		return GetFileOutput{}, BusinessError{Code: "NOT_READY", Msg: "file is not downloaded yet"}
	}

	return GetFileOutput{Data: file.Data}, nil
}

// isHTTPURL accepts only absolute http(s) URLs with a host. Which hosts are reachable is
// decided by the worker's HTTP client at connect time (see temporal.NewHTTPClient).
func isHTTPURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}
