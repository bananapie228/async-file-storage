package domain

import "time"

type Status string

const (
	StatusProcess Status = "PROCESS"
	StatusDone    Status = "DONE"
	StatusError   Status = "ERROR"
)

type DownloadRequest struct {
	ID        int
	Status    Status
	CreatedAt time.Time
}

// FileInfo is a file's metadata, without its content.
type FileInfo struct {
	ID         int
	RequestID  int
	URL        string
	Error      *string // nil when the file has no error
	Downloaded bool    // content is stored; false while the file is still pending
}

// FileEntry is a file with its content.
type FileEntry struct {
	FileInfo
	Data []byte
}
