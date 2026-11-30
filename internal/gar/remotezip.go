package gar

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

const rangeWindow = 4 << 20

type remoteZIP struct {
	ctx          context.Context
	client       *http.Client
	url          string
	size         int64
	validator    string
	buffer       []byte
	bufferOffset int64
}

func DownloadSnapshot(
	ctx context.Context, client *http.Client, location, directory string, regions []string,
) (string, func(), error) {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Hour)
	defer cancel()

	remote := &remoteZIP{ctx: ctx, client: client, url: location, bufferOffset: -1}
	probeCtx, stopProbe := context.WithTimeout(ctx, 45*time.Second)
	response, err := remote.request(probeCtx, 0, 0)
	if err != nil {
		stopProbe()
		return "", nil, err
	}
	if response.StatusCode == http.StatusOK {
		response.Body.Close()
		stopProbe()
		return Download(ctx, client, location, directory)
	}
	remote.size, err = rangeSize(response, 0, 0)
	if err == nil {
		_, err = io.CopyN(io.Discard, response.Body, 1)
	}
	remote.validator = response.Header.Get("ETag")
	if remote.validator == "" || strings.HasPrefix(remote.validator, "W/") {
		remote.validator = response.Header.Get("Last-Modified")
	}
	response.Body.Close()
	stopProbe()
	if err != nil {
		return "", nil, err
	}

	archive, err := zip.NewReader(remote, remote.size)
	if err != nil {
		return "", nil, fmt.Errorf("read remote GAR ZIP directory: %w", err)
	}
	entries, err := selectEntries(archive, regions, true)
	if err != nil {
		return "", nil, err
	}

	file, err := os.CreateTemp(directory, "pg-gar-regions-*.zip")
	if err != nil {
		return "", nil, err
	}
	name := file.Name()
	cleanup := func() { _ = os.Remove(name) }
	writer := zip.NewWriter(file)

	copyErr := func() error {
		if version := versionEntry(archive); version != nil {
			if err := writer.Copy(version); err != nil {
				return fmt.Errorf("download %s: %w", version.Name, err)
			}
		}
		for _, entry := range entries {
			if err := writer.Copy(entry.File); err != nil {
				return fmt.Errorf("download %s: %w", entry.Name, err)
			}
		}
		return nil
	}()
	if err := errors.Join(copyErr, writer.Close(), file.Close()); err != nil {
		cleanup()
		return "", nil, err
	}
	return name, cleanup, nil
}

func (r *remoteZIP) ReadAt(dst []byte, offset int64) (int, error) {
	if offset < 0 {
		return 0, errors.New("negative archive offset")
	}
	n := 0
	for len(dst) > 0 && offset < r.size {
		if offset < r.bufferOffset || offset >= r.bufferOffset+int64(len(r.buffer)) || len(r.buffer) == 0 {
			if err := r.fill(offset); err != nil {
				return n, err
			}
		}
		copied := copy(dst, r.buffer[offset-r.bufferOffset:])
		n += copied
		offset += int64(copied)
		dst = dst[copied:]
	}
	if len(dst) != 0 {
		return n, io.EOF
	}
	return n, nil
}

func (r *remoteZIP) fill(offset int64) error {
	start := offset / rangeWindow * rangeWindow
	end := min(start+rangeWindow, r.size) - 1
	requestCtx, cancel := context.WithTimeout(r.ctx, 2*time.Minute)
	defer cancel()

	response, err := r.request(requestCtx, start, end)
	if err != nil {
		return err
	}
	defer response.Body.Close()

	size, err := rangeSize(response, start, end)
	if err != nil {
		return err
	}
	if size != r.size {
		return errors.New("remote archive size changed during download")
	}

	length := int(end - start + 1)
	if cap(r.buffer) < length {
		r.buffer = make([]byte, length)
	}
	r.buffer = r.buffer[:length]
	r.bufferOffset = -1
	if _, err := io.ReadFull(response.Body, r.buffer); err != nil {
		r.buffer = r.buffer[:0]
		return err
	}
	r.bufferOffset = start
	return nil
}

func (r *remoteZIP) request(ctx context.Context, start, end int64) (*http.Response, error) {
	req, err := newRequest(ctx, r.url)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	req.Header.Set("Accept-Encoding", "identity")
	if r.validator != "" {
		req.Header.Set("If-Range", r.validator)
	}
	return r.client.Do(req)
}

func rangeSize(response *http.Response, start, end int64) (int64, error) {
	if response.StatusCode != http.StatusPartialContent {
		return 0, fmt.Errorf("GAR archive range request returned HTTP %d", response.StatusCode)
	}
	var actualStart, actualEnd, total int64
	header := response.Header.Get("Content-Range")
	n, err := fmt.Sscanf(header, "bytes %d-%d/%d", &actualStart, &actualEnd, &total)
	if err != nil || n != 3 || actualStart != start || actualEnd != end || total <= actualEnd {
		return 0, fmt.Errorf("unexpected GAR archive Content-Range %q for bytes %d-%d", header, start, end)
	}
	return total, nil
}
