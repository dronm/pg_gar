package gar

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

const DefaultCatalog = "https://fias-file.nalog.ru/WebServices/Public/GetAllDownloadFileInfo"

type Release struct {
	ID       int64
	Snapshot string
	Delta    string
}

func FetchReleases(ctx context.Context, client *http.Client, catalog string) ([]Release, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	resp, err := get(ctx, client, catalog)
	if err != nil {
		return nil, fmt.Errorf("FNS release catalog: %w", err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, fmt.Errorf("read FNS release catalog: %w", err)
	}
	return parseReleases(data)
}

func parseReleases(data []byte) ([]Release, error) {
	var records []struct {
		VersionID      json.RawMessage
		GarXMLFullURL  string
		GarXMLDeltaURL string
	}
	if err := json.Unmarshal([]byte(strings.TrimPrefix(string(data), "\ufeff")), &records); err != nil {
		return nil, fmt.Errorf("decode FNS release catalog: %w", err)
	}

	releases := make([]Release, 0, len(records))
	seen := make(map[int64]bool, len(records))
	for _, record := range records {
		id, err := strconv.ParseInt(strings.Trim(string(record.VersionID), `"`), 10, 64)
		if err != nil || id <= 0 {
			return nil, fmt.Errorf("invalid FNS version ID %s", record.VersionID)
		}
		if seen[id] {
			return nil, fmt.Errorf("duplicate FNS version ID %d", id)
		}
		seen[id] = true
		releases = append(releases, Release{
			ID: id, Snapshot: strings.TrimSpace(record.GarXMLFullURL), Delta: strings.TrimSpace(record.GarXMLDeltaURL),
		})
	}
	if len(releases) == 0 {
		return nil, errors.New("FNS release catalog is empty")
	}
	slices.SortFunc(releases, func(a, b Release) int { return cmp.Compare(a.ID, b.ID) })
	return releases, nil
}

func LatestSnapshot(releases []Release) (Release, error) {
	for i := len(releases) - 1; i >= 0; i-- {
		if releases[i].Snapshot != "" {
			return releases[i], nil
		}
	}
	return Release{}, errors.New("FNS catalog contains no full GAR snapshot")
}

func PendingDeltas(releases []Release, checkpoint int64) ([]Release, error) {
	index := slices.IndexFunc(releases, func(r Release) bool { return r.ID == checkpoint })
	if index < 0 {
		return nil, fmt.Errorf("installed release %d is outside the available catalog; run init with a current full snapshot", checkpoint)
	}
	pending := releases[index+1:]
	for _, release := range pending {
		if release.Delta == "" {
			return nil, fmt.Errorf("delta for release %d is unavailable; run init with a current full snapshot", release.ID)
		}
	}
	return pending, nil
}

func Download(ctx context.Context, client *http.Client, location, directory string) (string, func(), error) {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Hour)
	defer cancel()
	response, err := get(ctx, client, location)
	if err != nil {
		return "", nil, err
	}
	defer response.Body.Close()

	file, err := os.CreateTemp(directory, "pg-gar-*.zip")
	if err != nil {
		return "", nil, err
	}

	name := file.Name()
	cleanup := func() { _ = os.Remove(name) }
	_, copyErr := io.Copy(file, response.Body)
	closeErr := file.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		cleanup()
		return "", nil, err
	}
	return name, cleanup, nil
}

func newRequest(ctx context.Context, location string) (*http.Request, error) {
	parsed, err := url.Parse(location)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
		return nil, errors.New("expected an HTTP or HTTPS source URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, location, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "pg-gar")
	return req, nil
}

func get(ctx context.Context, client *http.Client, location string) (*http.Response, error) {
	req, err := newRequest(ctx, location)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("%s%s returned HTTP %d", req.URL.Host, req.URL.EscapedPath(), resp.StatusCode)
	}
	return resp, nil
}
