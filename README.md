# Async File Downloader

An asynchronous file downloading service built with **Go**, **Temporal**, and **PostgreSQL**. This system allows users to submit a list of URLs to be downloaded in the background, tracks the status of the request, and provides access to the downloaded files.

## Features

- **Asynchronous Processing**: Uses Temporal workflows to manage resilient file downloads.
- **Reliable Storage**: Stores file metadata and content (as BLOB) in PostgreSQL.
- **REST API**: Clean API for submitting requests and checking status.
- **Retry Mechanism**: Automatically retries failed downloads with exponential backoff.
- **Scalable Architecture**: Decoupled API and Worker services.
- **Automatic Schema Creation**: The application initializes the database schema on startup.

## Tech Stack

- **Go** (1.25+)
- **Temporal** (Workflow Orchestration)
- **PostgreSQL** (Database)
- **Docker & Docker Compose**

## Architecture

The project follows a **Clean Architecture** approach:

```mermaid
graph TD
    Client[Client] -->|HTTP POST /downloads| API[API Server]
    API -->|Start Workflow| Temporal[Temporal Cluster]
    API -->|Create Request| DB[(PostgreSQL)]

    Worker[Temporal Worker] -->|Poll Task Queue| Temporal
    Worker -->|Execute Activity| Internet[Internet]
    Worker -->|Save File| DB
```

## Configuration

Copy `.env.example` to `.env` and update values:

```
cp .env.example .env
```

`DB_URL` is used if present. If it is empty, the app builds the connection string from `DB_USER`, `DB_PASSWORD`, `DB_HOST`, `DB_PORT`, and `DB_NAME`.

## Run

Either run everything in Docker:

```
docker-compose up -d --build
```

Or start only the infrastructure in Docker and run the Go processes locally (useful while developing). Don't mix the two: the `api` container and `go run ./cmd/api` both need port 8080.

```
docker-compose up -d postgres temporal temporal-ui
```

Terminal 1: Temporal worker
```
go run ./cmd/worker
```

Terminal 2: API server
```
go run ./cmd/api
```

The API listens on `:8080`, the Temporal UI on `:8081`.

## API

### 1) Create download request

`POST /downloads`

Request body:
```json
{
  "files": [
    {"url": "https://google.com"},
    {"url": "https://www.w3.org/WAI/ER/tests/xhtml/testfiles/resources/pdf/dummy.pdf"}
  ],
  "timeout": "60s"
}
```

Response:
```json
{
  "id": 12,
  "status": "PROCESS"
}
```

### 2) Check request status

`GET /downloads/{id}`

Response (success):
```json
{
  "id": 12,
  "status": "DONE",
  "files": [
    {"url": "https://google.com", "file_id": 79},
    {"url": "https://www.w3.org/WAI/ER/tests/xhtml/testfiles/resources/pdf/dummy.pdf", "file_id": 80}
  ]
}
```

Response (partial errors):
```json
{
  "id": 12,
  "status": "DONE",
  "files": [
    {"url": "https://bad.host/file", "error": {"code": "DOWNLOAD_FAILED"}},
    {"url": "https://google.com", "file_id": 80}
  ]
}
```

### 3) Download file

`GET /downloads/{id}/files/{file_id}`

Response: binary stream with `Content-Type: application/octet-stream`.

## Tests

Run all tests:
```
go test ./...
```

Run only usecase tests:
```
go test ./internal/usecase_test
```

## Notes

- Limits per request: at most 100 URLs, `timeout` up to `1h`, body up to 1 MiB. Over the URL or timeout limit returns `400 INVALID_INPUT`; a larger body returns `413 REQUEST_TOO_LARGE`.
- Request-level timeout is enforced for the entire download batch.
- If a file fails to download, the rest continue.
- A URL listed more than once is downloaded once; each entry keeps its own `file_id` with the same content.
- Only absolute `http`/`https` URLs are accepted (others get `400 INVALID_INPUT`). The worker only connects to public addresses: URLs that resolve or redirect to loopback, private, link-local (e.g. cloud metadata) or other internal addresses fail with `BLOCKED_URL`.
- Errors are stored per file as `TIMEOUT`, `DOWNLOAD_FAILED`, `TOO_LARGE` (files over 50 MiB), or `BLOCKED_URL`.
- If the download job still fails after its retries, or could not be started at all (the create call then returns 500), the request ends with status `ERROR`.
- While a request is `PROCESS` (or if it ended `ERROR`), files not downloaded yet are listed with only their `url`; downloading one returns `{"error": {"code": "NOT_READY"}}`.
