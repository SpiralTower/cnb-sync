package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseVersionNormalizesAndOrdersNumerically(t *testing.T) {
	t.Parallel()
	version, err := ParseVersion("0.1.10")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := version.String(), "v0.1.10"; got != want {
		t.Fatalf("String() = %q, want %q", got, want)
	}
	tests := []struct {
		newer string
		older string
	}{
		{newer: "v0.1.10", older: "v0.1.9"},
		{newer: "v1.0.0", older: "v0.99.99"},
		{newer: "v0.2.0", older: "v0.1.99"},
	}
	for _, test := range tests {
		newer, err := ParseVersion(test.newer)
		if err != nil {
			t.Fatal(err)
		}
		older, err := ParseVersion(test.older)
		if err != nil {
			t.Fatal(err)
		}
		if newer.Compare(older) != 1 || older.Compare(newer) != -1 || newer.Compare(newer) != 0 {
			t.Fatalf("compare %s and %s = %d, %d", newer, older, newer.Compare(older), older.Compare(newer))
		}
	}
}

func TestParseVersionRejectsNonReleaseTags(t *testing.T) {
	t.Parallel()
	for _, value := range []string{"", "dev", "v1", "v1.2", "v1.2.3.4", "v1.2.3-rc1", "v1.2.x"} {
		if _, err := ParseVersion(value); err == nil {
			t.Fatalf("ParseVersion(%q) succeeded", value)
		}
	}
}

func TestLatestReadsVersionFromRedirect(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/latest" {
			http.NotFound(w, request)
			return
		}
		http.Redirect(w, request, "/SpiralTower/cnb-sync/releases/tag/v0.1.10", http.StatusFound)
	}))
	defer server.Close()

	client := NewClient()
	client.LatestURL = server.URL + "/latest"
	version, err := client.Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got, want := version.String(), "v0.1.10"; got != want {
		t.Fatalf("Latest() = %s, want %s", got, want)
	}
}

func TestLatestRejectsInvalidReleaseTag(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		http.Redirect(w, request, "/SpiralTower/cnb-sync/releases/tag/nightly", http.StatusFound)
	}))
	defer server.Close()

	client := NewClient()
	client.LatestURL = server.URL + "/latest"
	if _, err := client.Latest(context.Background()); err == nil {
		t.Fatal("Latest() accepted an invalid release tag")
	}
}

func TestChecksumForAssetAcceptsSHA256SumFormats(t *testing.T) {
	t.Parallel()
	data := []byte("release payload")
	sum := sha256.Sum256(data)
	want := hex.EncodeToString(sum[:])
	for name, checksums := range map[string]string{
		"two spaces": want + "  cnb-sync-linux-amd64\n",
		"binary":     want + " *cnb-sync-linux-amd64\n",
		"two assets": checksumLine([]byte("other"), "other") + want + "  cnb-sync-linux-amd64\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := checksumForAsset(strings.NewReader(checksums), "cnb-sync-linux-amd64")
			if err != nil {
				t.Fatal(err)
			}
			if hex.EncodeToString(got[:]) != want {
				t.Fatalf("checksum = %x, want %s", got, want)
			}
		})
	}
}

func TestInstallSelectsArchitectureAssetAndReplacesExecutable(t *testing.T) {
	for _, architecture := range []string{"amd64", "arm64"} {
		t.Run(architecture, func(t *testing.T) {
			payload := []byte("release-" + architecture)
			server := httptest.NewServer(releaseHandler("v1.2.3", map[string][]byte{
				"cnb-sync-linux-amd64": []byte("release-amd64"),
				"cnb-sync-linux-arm64": []byte("release-arm64"),
			}))
			defer server.Close()

			target := writeUpdateTestFile(t, []byte("old"), 0o755)
			client := NewClient()
			client.ReleaseBaseURL = server.URL + "/download"
			client.executable = func() (string, error) { return target, nil }
			client.goarch = architecture

			if err := client.Install(context.Background(), Version{Major: 1, Minor: 2, Patch: 3}); err != nil {
				t.Fatal(err)
			}
			assertUpdateFile(t, target, payload, 0o755)
		})
	}
}

func TestInstallFollowsReleaseAssetRedirects(t *testing.T) {
	t.Parallel()
	payload := []byte("redirected release")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/download/v1.2.3/checksums.txt":
			http.Redirect(w, request, "/assets/checksums.txt", http.StatusFound)
		case "/download/v1.2.3/cnb-sync-linux-amd64":
			http.Redirect(w, request, "/assets/cnb-sync-linux-amd64", http.StatusFound)
		case "/assets/checksums.txt":
			_, _ = io.WriteString(w, checksumLine(payload, "cnb-sync-linux-amd64"))
		case "/assets/cnb-sync-linux-amd64":
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, request)
		}
	}))
	defer server.Close()

	target := writeUpdateTestFile(t, []byte("old"), 0o755)
	client := NewClient()
	client.ReleaseBaseURL = server.URL + "/download"
	client.executable = func() (string, error) { return target, nil }
	client.goarch = "amd64"

	if err := client.Install(context.Background(), Version{Major: 1, Minor: 2, Patch: 3}); err != nil {
		t.Fatal(err)
	}
	assertUpdateFile(t, target, payload, 0o755)
}

func TestInstallUsesDownloadClientForReleaseAssets(t *testing.T) {
	t.Parallel()
	payload := []byte("slow release")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		time.Sleep(60 * time.Millisecond)
		switch filepath.Base(request.URL.Path) {
		case "checksums.txt":
			_, _ = io.WriteString(w, checksumLine(payload, "cnb-sync-linux-amd64"))
		case "cnb-sync-linux-amd64":
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, request)
		}
	}))
	defer server.Close()

	target := writeUpdateTestFile(t, []byte("old"), 0o755)
	client := NewClient()
	client.ReleaseBaseURL = server.URL + "/download"
	client.httpClient = &http.Client{Timeout: 20 * time.Millisecond}
	client.downloadClient = &http.Client{Timeout: time.Second}
	client.executable = func() (string, error) { return target, nil }
	client.goarch = "amd64"

	if err := client.Install(context.Background(), Version{Major: 1, Minor: 2, Patch: 3}); err != nil {
		t.Fatal(err)
	}
	assertUpdateFile(t, target, payload, 0o755)
}

func TestInstallReplacesResolvedSymlinkTarget(t *testing.T) {
	t.Parallel()
	payload := []byte("new release")
	server := httptest.NewServer(releaseHandler("v1.2.3", map[string][]byte{
		"cnb-sync-linux-amd64": payload,
	}))
	defer server.Close()

	directory := t.TempDir()
	target := filepath.Join(directory, "cnb-sync-real")
	if err := os.WriteFile(target, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(directory, "cnb-sync")
	if err := os.Symlink(filepath.Base(target), link); err != nil {
		t.Fatal(err)
	}
	client := NewClient()
	client.ReleaseBaseURL = server.URL + "/download"
	client.executable = func() (string, error) { return link, nil }
	client.goarch = "amd64"

	if err := client.Install(context.Background(), Version{Major: 1, Minor: 2, Patch: 3}); err != nil {
		t.Fatal(err)
	}
	assertUpdateFile(t, target, payload, 0o755)
	linkTarget, err := os.Readlink(link)
	if err != nil {
		t.Fatal(err)
	}
	if linkTarget != filepath.Base(target) {
		t.Fatalf("symlink target = %q", linkTarget)
	}
}

func TestInstallFailuresPreserveExecutable(t *testing.T) {
	const checksummed = "checksummed release"
	tests := map[string]http.HandlerFunc{
		"checksum mismatch": func(w http.ResponseWriter, request *http.Request) {
			switch filepath.Base(request.URL.Path) {
			case "checksums.txt":
				_, _ = io.WriteString(w, checksumLine([]byte("different release"), "cnb-sync-linux-amd64"))
			case "cnb-sync-linux-amd64":
				_, _ = io.WriteString(w, checksummed)
			default:
				http.NotFound(w, request)
			}
		},
		"download failure": func(w http.ResponseWriter, request *http.Request) {
			switch filepath.Base(request.URL.Path) {
			case "checksums.txt":
				_, _ = io.WriteString(w, checksumLine([]byte(checksummed), "cnb-sync-linux-amd64"))
			default:
				http.Error(w, "download failed", http.StatusInternalServerError)
			}
		},
		"missing asset checksum": func(w http.ResponseWriter, request *http.Request) {
			if filepath.Base(request.URL.Path) == "checksums.txt" {
				_, _ = io.WriteString(w, checksumLine([]byte(checksummed), "another-asset"))
				return
			}
			_, _ = io.WriteString(w, checksummed)
		},
		"interrupted download": func(w http.ResponseWriter, request *http.Request) {
			if filepath.Base(request.URL.Path) == "checksums.txt" {
				_, _ = io.WriteString(w, checksumLine([]byte(checksummed), "cnb-sync-linux-amd64"))
				return
			}
			w.Header().Set("Content-Length", fmt.Sprint(len(checksummed)+10))
			_, _ = io.WriteString(w, checksummed)
		},
	}
	for name, handler := range tests {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(handler)
			defer server.Close()
			target := writeUpdateTestFile(t, []byte("old executable"), 0o750)
			client := NewClient()
			client.ReleaseBaseURL = server.URL + "/download"
			client.executable = func() (string, error) { return target, nil }
			client.goarch = "amd64"

			if err := client.Install(context.Background(), Version{Major: 1, Minor: 2, Patch: 3}); err == nil {
				t.Fatal("Install() succeeded")
			}
			assertUpdateFile(t, target, []byte("old executable"), 0o750)
			assertNoUpdateTemporaryFiles(t, filepath.Dir(target))
		})
	}
}

func TestInstallRenameFailurePreservesExecutableAndCleansTemporaryFile(t *testing.T) {
	t.Parallel()
	payload := []byte("new release")
	server := httptest.NewServer(releaseHandler("v1.2.3", map[string][]byte{
		"cnb-sync-linux-amd64": payload,
	}))
	defer server.Close()

	target := writeUpdateTestFile(t, []byte("old executable"), 0o750)
	client := NewClient()
	client.ReleaseBaseURL = server.URL + "/download"
	client.executable = func() (string, error) { return target, nil }
	client.goarch = "amd64"
	client.rename = func(string, string) error {
		return errors.New("injected rename failure")
	}

	if err := client.Install(context.Background(), Version{Major: 1, Minor: 2, Patch: 3}); err == nil {
		t.Fatal("Install() succeeded")
	}
	assertUpdateFile(t, target, []byte("old executable"), 0o750)
	assertNoUpdateTemporaryFiles(t, filepath.Dir(target))
}

func releaseHandler(version string, assets map[string][]byte) http.Handler {
	var checksums strings.Builder
	for name, data := range assets {
		checksums.WriteString(checksumLine(data, name))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		prefix := "/download/" + version + "/"
		name, ok := strings.CutPrefix(request.URL.Path, prefix)
		if !ok {
			http.NotFound(w, request)
			return
		}
		if name == "checksums.txt" {
			_, _ = io.WriteString(w, checksums.String())
			return
		}
		data, ok := assets[name]
		if !ok {
			http.NotFound(w, request)
			return
		}
		_, _ = w.Write(data)
	})
}

func checksumLine(data []byte, name string) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]) + "  " + name + "\n"
}

func writeUpdateTestFile(t *testing.T, data []byte, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cnb-sync")
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func assertUpdateFile(t *testing.T, path string, want []byte, mode os.FileMode) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("%s = %q, want %q", path, got, want)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if gotMode := info.Mode().Perm(); gotMode != mode {
		t.Fatalf("%s mode = %o, want %o", path, gotMode, mode)
	}
}

func assertNoUpdateTemporaryFiles(t *testing.T, directory string) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(directory, ".cnb-sync-update-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Fatalf("update temporary files remain: %v", matches)
	}
}
