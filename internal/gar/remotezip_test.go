package gar

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDownloadSnapshotSelectsRegions(t *testing.T) {
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	files := snapshotFiles(false)
	names := make([]string, 0, len(files))
	for name := range files {
		if !strings.HasPrefix(name, "50/") {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		file, err := writer.Create(name)
		check(t, err)
		_, err = io.WriteString(file, files[name])
		check(t, err)
	}

	// Store an oversized unselected entry to verify the client avoids its data.
	ignored, err := writer.CreateHeader(&zip.FileHeader{Name: "50/AS_HOUSES_20261120_TEST.XML", Method: zip.Store})
	check(t, err)
	_, err = ignored.Write(make([]byte, 3*rangeWindow))
	check(t, err)
	check(t, writer.Close())

	var transferred atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "gar.zip", time.Unix(1700000000, 0), bytes.NewReader(archive.Bytes()))
		if n, err := strconv.ParseInt(w.Header().Get("Content-Length"), 10, 64); err == nil {
			transferred.Add(n)
		}
	}))
	defer server.Close()

	path, cleanup, err := DownloadSnapshot(context.Background(), server.Client(), server.URL, t.TempDir(), []string{"72"})
	check(t, err)
	defer cleanup()
	selected, err := zip.OpenReader(path)
	check(t, err)
	defer selected.Close()
	if len(selected.File) != 8 {
		t.Fatalf("expected four dictionaries and four region files, found %d entries", len(selected.File))
	}
	for _, file := range selected.File {
		if strings.Contains(file.Name, "/") && !strings.HasPrefix(file.Name, "72/") {
			t.Fatalf("downloaded an unselected region entry %s", file.Name)
		}
	}
	stat, err := os.Stat(path)
	check(t, err)
	if stat.Size() >= rangeWindow || transferred.Load() >= int64(archive.Len()) {
		t.Fatalf("selected ZIP is %d bytes, downloaded %d of %d bytes", stat.Size(), transferred.Load(), archive.Len())
	}
}
