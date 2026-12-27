package box

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// upload.go — artifacts (screenshots, recordings, sandbox_get files) are PUT to presigned URLs from control.
// The box has no cloud credentials, so this is the only way to upload. Content-Length is always set (S3 rejects
// chunked PUTs); the box picks Content-Type, so control must not sign Content-Type into the URL.

var uploadClient = &http.Client{Timeout: 10 * time.Minute}

func PutPresigned(ctx context.Context, uploadURL, contentType string, body io.Reader, size int64) error {
	if !strings.HasPrefix(uploadURL, "https://") && !strings.HasPrefix(uploadURL, "http://") {
		return fmt.Errorf("uploadUrl must be an http(s) presigned URL")
	}
	// Zero bytes: a non-nil body (os.File) with ContentLength 0 makes the http client treat the length as unknown and send chunked; S3 returns 501.
	if size == 0 {
		body = http.NoBody
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, body)
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", contentType)
	resp, err := uploadClient.Do(req)
	if err != nil {
		return fmt.Errorf("upload: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("upload: HTTP %d: %s", resp.StatusCode, bytes.TrimSpace(msg))
	}
	return nil
}

func PutPresignedBytes(ctx context.Context, uploadURL, contentType string, data []byte) error {
	return PutPresigned(ctx, uploadURL, contentType, bytes.NewReader(data), int64(len(data)))
}

func PutPresignedFile(ctx context.Context, uploadURL, contentType, path string) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	return st.Size(), PutPresigned(ctx, uploadURL, contentType, f, st.Size())
}

// GetPresignedFile downloads an artifact from a presigned URL given by control into path and returns the bytes downloaded.
// As with uploads, the box has no cloud credentials and only uses presigned URLs.
func GetPresignedFile(ctx context.Context, url, path string) (int64, error) {
	if !strings.HasPrefix(url, "https://") && !strings.HasPrefix(url, "http://") {
		return 0, fmt.Errorf("url must be an http(s) presigned URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := uploadClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("download: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return 0, fmt.Errorf("download: HTTP %d: %s", resp.StatusCode, bytes.TrimSpace(msg))
	}
	f, err := os.Create(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	return io.Copy(f, resp.Body)
}
