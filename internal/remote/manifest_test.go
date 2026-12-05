package remote

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const testArchiveName = "app_20261205T120000Z.tar.gz.age"

func TestSplitParts(t *testing.T) {
	t.Parallel()
	const mib = int64(1024 * 1024)
	tests := []struct {
		name     string
		total    int64
		partSize int64
		want     []int64
	}{
		{name: "exact 256 MiB", total: 512 * mib, partSize: 256 * mib, want: []int64{256 * mib, 256 * mib}},
		{name: "final short part", total: 513 * mib, partSize: 256 * mib, want: []int64{256 * mib, 256 * mib, mib}},
		{name: "single part", total: 7, partSize: 256 * mib, want: []int64{7}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := splitParts(test.total, test.partSize); !reflect.DeepEqual(got, test.want) {
				t.Fatalf("splitParts() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestBuildManifestHashesAndOrdersParts(t *testing.T) {
	t.Parallel()
	data := []byte("abcdefghij")
	local := writeManifestArchive(t, data)
	manifest, err := buildManifest(local, "app", testArchiveName, "0102030405060708", 4,
		time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if manifest.TotalSize != int64(len(data)) || manifest.PartSize != 4 {
		t.Fatalf("manifest sizes = %d, %d", manifest.TotalSize, manifest.PartSize)
	}
	if len(manifest.Parts) != 3 {
		t.Fatalf("part count = %d", len(manifest.Parts))
	}
	wantSizes := []int64{4, 4, 2}
	wantNames := []string{"part-000000", "part-000001", "part-000002"}
	for index, part := range manifest.Parts {
		if part.Name != wantNames[index] || part.Size != wantSizes[index] {
			t.Fatalf("parts[%d] = %+v", index, part)
		}
		sum := sha256.Sum256(data[int64(index)*4 : int64(index)*4+part.Size])
		if part.SHA256 != hex.EncodeToString(sum[:]) {
			t.Fatalf("parts[%d] sha256 = %s, want %x", index, part.SHA256, sum)
		}
	}
	sum := sha256.Sum256(data)
	if manifest.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("archive sha256 = %s, want %x", manifest.SHA256, sum)
	}
}

func TestBuildManifestSinglePart(t *testing.T) {
	t.Parallel()
	data := []byte("single part")
	manifest, err := buildManifest(writeManifestArchive(t, data), "app", testArchiveName,
		"0102030405060708", 256*1024*1024, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest.Parts) != 1 || manifest.Parts[0].Size != int64(len(data)) {
		t.Fatalf("parts = %+v", manifest.Parts)
	}
}

func TestManifestSerializationRoundTrip(t *testing.T) {
	t.Parallel()
	manifest, err := buildManifest(writeManifestArchive(t, []byte("manifest")), "app", testArchiveName,
		"0102030405060708", 4, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	data, err := manifestBytes(manifest)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := parseManifest(data, "app", testArchiveName)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(parsed, manifest) {
		t.Fatalf("parsed manifest = %+v, want %+v", parsed, manifest)
	}
	for _, field := range []string{"version", "set_id", "total_size", "sha256", "parts"} {
		if !strings.Contains(string(data), `"`+field+`"`) {
			t.Fatalf("manifest JSON does not contain %q:\n%s", field, data)
		}
	}
}

func TestManifestSerializationRejectsOversizedManifest(t *testing.T) {
	t.Parallel()
	partCount := maxManifestSize/128 + 1
	manifest := &Manifest{
		Version:   manifestVersion,
		Archive:   testArchiveName,
		Profile:   "app",
		SetID:     "0102030405060708",
		CreatedAt: time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC).Format(time.RFC3339),
		TotalSize: int64(partCount),
		PartSize:  1,
		SHA256:    strings.Repeat("a", 64),
		Parts:     make([]Part, partCount),
	}
	for index := range manifest.Parts {
		manifest.Parts[index] = Part{
			Name:   fmt.Sprintf("%s%06d", partNamePrefix, index),
			Size:   1,
			SHA256: strings.Repeat("b", 64),
		}
	}
	if _, err := manifestBytes(manifest); err == nil || !strings.Contains(err.Error(), "manifest exceeds size limit") {
		t.Fatalf("manifestBytes() error = %v, want size limit error", err)
	}
}

func TestManifestValidationRejectsInvalidData(t *testing.T) {
	t.Parallel()
	valid, err := buildManifest(writeManifestArchive(t, []byte("abcdefghij")), "app", testArchiveName,
		"0102030405060708", 4, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	tests := map[string]func(*Manifest){
		"version": func(m *Manifest) { m.Version = 2 },
		"path traversal": func(m *Manifest) {
			m.Archive = "../" + m.Archive
		},
		"duplicate part": func(m *Manifest) {
			m.Parts = append(m.Parts[:1], append([]Part{m.Parts[0]}, m.Parts[1:]...)...)
		},
		"illegal size": func(m *Manifest) {
			m.Parts[0].Size = m.PartSize + 1
		},
		"bad part hash": func(m *Manifest) {
			m.Parts[0].SHA256 = strings.Repeat("z", 64)
		},
		"total mismatch": func(m *Manifest) {
			m.TotalSize++
		},
		"missing part": func(m *Manifest) {
			m.Parts = m.Parts[:len(m.Parts)-1]
		},
		"set id":           func(m *Manifest) { m.SetID = "short" },
		"created at":       func(m *Manifest) { m.CreatedAt = "yesterday" },
		"bad archive hash": func(m *Manifest) { m.SHA256 = "abc" },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			manifest := *valid
			manifest.Parts = append([]Part(nil), valid.Parts...)
			mutate(&manifest)
			data, err := json.Marshal(manifest)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := parseManifest(data, "app", testArchiveName); err == nil {
				t.Fatal("parseManifest() accepted invalid manifest")
			}
		})
	}
}

func TestManifestRejectsUnknownFieldsAndWrongArchive(t *testing.T) {
	t.Parallel()
	valid, err := buildManifest(writeManifestArchive(t, []byte("data")), "app", testArchiveName,
		"0102030405060708", 4, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	data, err := manifestBytes(valid)
	if err != nil {
		t.Fatal(err)
	}
	unknown := bytes.Replace(data, []byte(`"version": 1,`), []byte(`"version": 1, "unexpected": true,`), 1)
	if _, err := parseManifest(unknown, "app", testArchiveName); err == nil {
		t.Fatal("parseManifest() accepted an unknown field")
	}
	if _, err := parseManifest(data, "other", testArchiveName); err == nil {
		t.Fatal("parseManifest() accepted the wrong profile")
	}
}

func writeManifestArchive(t *testing.T, data []byte) string {
	t.Helper()
	name := filepath.Join(t.TempDir(), testArchiveName)
	if err := os.WriteFile(name, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return name
}

func TestPartNamesAreFixedWidth(t *testing.T) {
	t.Parallel()
	if got := fmt.Sprintf("%s%06d", partNamePrefix, 12); got != "part-000012" {
		t.Fatalf("part name = %q", got)
	}
}
