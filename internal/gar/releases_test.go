package gar

import (
	"slices"
	"testing"
)

func TestPendingDeltas(t *testing.T) {
	releases, err := parseReleases([]byte(`[
		{"VersionId":20261127,"GarXMLFullURL":"https://example.org/full.zip","GarXMLDeltaURL":"https://example.org/27.zip"},
		{"versionId":"20261120","garXMLFullUrl":"https://example.org/old.zip"},
		{"VersionId":20261124,"GarXMLDeltaURL":"https://example.org/24.zip"}
	]`))
	check(t, err)

	snapshot, err := LatestSnapshot(releases)
	check(t, err)
	if snapshot.ID != 20261127 {
		t.Fatalf("unexpected snapshot %d", snapshot.ID)
	}
	pending, err := PendingDeltas(releases, 20261120)
	check(t, err)
	if len(pending) != 2 || pending[0].ID != 20261124 || pending[1].ID != 20261127 {
		t.Fatalf("unexpected delta sequence %v", pending)
	}
	if _, err := PendingDeltas(releases, 20261113); err == nil {
		t.Fatal("accepted an unavailable checkpoint")
	}
	gap := slices.Clone(releases)
	gap[1].Delta = ""
	if _, err := PendingDeltas(gap, 20261120); err == nil {
		t.Fatal("skipped a required release")
	}
}
