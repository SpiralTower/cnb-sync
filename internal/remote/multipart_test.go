package remote

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/SpiralTower/cnb-sync/internal/config"
	"github.com/SpiralTower/cnb-sync/internal/progress"
	"github.com/studio-b12/gowebdav"
)

func TestMultipartUploadListDownloadAndConcurrency(t *testing.T) {
	t.Parallel()
	server := newTestDAV(t, config.AuthBasic)
	defer server.Close()
	server.rejectExistingMKCOL()
	server.setPartDelay(40 * time.Millisecond)
	client, err := NewClient(server.config())
	if err != nil {
		t.Fatal(err)
	}
	uploadConfig := config.UploadConfig{PartSizeMiB: 1, Concurrency: 4, Retries: 0}
	client.ConfigureUpload(uploadConfig)
	profile := config.Profile{Name: "app", RemoteDir: "/app", MultipartUpload: true}
	data := bytes.Repeat([]byte("multipart-data-"), 4*1024*1024/len("multipart-data-"))
	local := writeArchive(t, data)

	var uploadOutput bytes.Buffer
	reporter := progress.New(&uploadOutput, int64(len(data)), "Upload", false)
	if err := client.UploadMultipart(profile, testArchiveName, local, false, uploadConfig, time.Now(), reporter); err != nil {
		t.Fatal(err)
	}
	reporter.Finish()
	if !strings.Contains(uploadOutput.String(), "100.0%") {
		t.Fatalf("upload progress = %q", uploadOutput.String())
	}
	manifestPath := "/dav/backup/app/" + testArchiveName + manifestSuffix
	if !server.has(manifestPath) {
		t.Fatal("final manifest was not published")
	}
	if server.has("/dav/backup/app/" + testArchiveName + stagingManifestSuffix) {
		t.Fatal("staging manifest was not cleaned up")
	}
	if got := server.maxPartPUT(); got != 4 {
		t.Fatalf("maximum concurrent part PUTs = %d, want 4", got)
	}

	archives, err := client.List(profile)
	if err != nil {
		t.Fatal(err)
	}
	if len(archives) != 1 || !archives[0].Multipart || archives[0].Size != int64(len(data)) {
		t.Fatalf("List() = %+v", archives)
	}

	var downloadOutput bytes.Buffer
	downloadReporter := progress.New(&downloadOutput, int64(len(data)), "Download", false)
	destination := t.TempDir() + "/" + testArchiveName
	if err := client.Download(profile, archives[0], destination, downloadReporter); err != nil {
		t.Fatal(err)
	}
	downloadReporter.Finish()
	if got := server.maxPartGET(); got != 4 {
		t.Fatalf("maximum concurrent part GETs = %d, want 4", got)
	}
	downloaded, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(downloaded, data) {
		t.Fatalf("downloaded archive differs: got %d bytes, want %d", len(downloaded), len(data))
	}
}

func TestMultipartUploadUsesIndependentDigestClients(t *testing.T) {
	t.Parallel()
	server := newTestDAV(t, config.AuthDigest)
	defer server.Close()
	client, err := NewClient(server.config())
	if err != nil {
		t.Fatal(err)
	}
	uploadConfig := config.UploadConfig{PartSizeMiB: 1, Concurrency: 2, Retries: 0}
	client.ConfigureUpload(uploadConfig)
	profile := config.Profile{Name: "app", RemoteDir: "/app", MultipartUpload: true}
	data := bytes.Repeat([]byte("digest-"), (3*1024*1024/2)/len("digest-"))
	if err := client.UploadMultipart(profile, testArchiveName, writeArchive(t, data), false,
		uploadConfig, time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	manifest, err := client.readManifest(profile, testArchiveName)
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest.Parts) != 2 {
		t.Fatalf("part count = %d, want 2", len(manifest.Parts))
	}
}

func TestMultipartFailureKeepsStagingAndResumeSkipsValidParts(t *testing.T) {
	t.Parallel()
	server := newTestDAV(t, config.AuthBasic)
	defer server.Close()
	client, err := NewClient(server.config())
	if err != nil {
		t.Fatal(err)
	}
	uploadConfig := config.UploadConfig{PartSizeMiB: 1, Concurrency: 4, Retries: 0}
	client.ConfigureUpload(uploadConfig)
	profile := config.Profile{Name: "app", RemoteDir: "/app", MultipartUpload: true}
	data := bytes.Repeat([]byte("resume-data-"), 3*1024*1024/len("resume-data-")+17)
	local := writeArchive(t, data)
	server.failPart("part-000003", 1)

	err = client.UploadMultipart(profile, testArchiveName, local, false, uploadConfig, time.Now(), nil)
	if err == nil {
		t.Fatal("UploadMultipart() succeeded despite part failure")
	}
	if server.has("/dav/backup/app/" + testArchiveName + manifestSuffix) {
		t.Fatal("failed upload published the final manifest")
	}
	if !server.has("/dav/backup/app/" + testArchiveName + stagingManifestSuffix) {
		t.Fatal("failed upload did not retain the staging manifest")
	}
	if _, err := os.Stat(local); err != nil {
		t.Fatalf("failed upload removed the local archive: %v", err)
	}
	for index := 0; index < 3; index++ {
		if got := server.putCount(fmt.Sprintf("part-%06d", index)); got != 1 {
			t.Fatalf("part %d upload count = %d, want 1", index, got)
		}
	}

	if err := client.ResumeMultipart(profile, testArchiveName, local, uploadConfig, nil); err != nil {
		t.Fatal(err)
	}
	if !server.has("/dav/backup/app/" + testArchiveName + manifestSuffix) {
		t.Fatal("resume did not publish the final manifest")
	}
	for index := 0; index < 3; index++ {
		if got := server.putCount(fmt.Sprintf("part-%06d", index)); got != 1 {
			t.Fatalf("resume re-uploaded valid part %d: count = %d", index, got)
		}
	}
	if got := server.putCount("part-000003"); got != 2 {
		t.Fatalf("failed part upload count = %d, want 2", got)
	}
}

func TestRetryClassification(t *testing.T) {
	t.Parallel()
	for code, want := range map[int]bool{
		400: false,
		401: false,
		403: false,
		404: false,
		408: true,
		429: true,
		500: true,
		503: true,
	} {
		if got := retryable(gowebdav.NewPathError("test", "/part", code)); got != want {
			t.Fatalf("retryable(%d) = %v, want %v", code, got, want)
		}
	}
}

func TestMultipartUploadRetriesTransientFailure(t *testing.T) {
	t.Parallel()
	server := newTestDAV(t, config.AuthBasic)
	defer server.Close()
	client, err := NewClient(server.config())
	if err != nil {
		t.Fatal(err)
	}
	uploadConfig := config.UploadConfig{PartSizeMiB: 2, Concurrency: 1, Retries: 1}
	client.ConfigureUpload(uploadConfig)
	profile := config.Profile{Name: "app", RemoteDir: "/app", MultipartUpload: true}
	data := bytes.Repeat([]byte("retry-upload-"), 4096)
	server.failPart("part-000000", 1)
	var output bytes.Buffer
	reporter := progress.New(&output, int64(len(data)), "Upload", false)
	if err := client.UploadMultipart(profile, testArchiveName, writeArchive(t, data), false,
		uploadConfig, time.Now(), reporter); err != nil {
		t.Fatal(err)
	}
	reporter.Finish()
	if got := server.putCount("part-000000"); got != 2 {
		t.Fatalf("part upload count = %d, want 2", got)
	}
	if !strings.Contains(output.String(), "100.0%") {
		t.Fatalf("retry progress did not finish at 100%%: %q", output.String())
	}
}

func TestMultipartDownloadRejectsMissingOrCorruptParts(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		mutate func(*testDAV, string)
	}{
		{
			name: "corrupt",
			mutate: func(server *testDAV, partPath string) {
				data := server.data(partPath)
				data[0] ^= 0xff
				server.put(partPath, data)
			},
		},
		{
			name: "missing",
			mutate: func(server *testDAV, partPath string) {
				server.mu.Lock()
				delete(server.files, partPath)
				server.mu.Unlock()
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			server := newTestDAV(t, config.AuthBasic)
			defer server.Close()
			client, err := NewClient(server.config())
			if err != nil {
				t.Fatal(err)
			}
			uploadConfig := config.UploadConfig{PartSizeMiB: 1, Concurrency: 2, Retries: 0}
			client.ConfigureUpload(uploadConfig)
			profile := config.Profile{Name: "app", RemoteDir: "/app", MultipartUpload: true}
			data := bytes.Repeat([]byte("download-check-"), 1024*1024/len("download-check-"))
			local := writeArchive(t, data)
			if err := client.UploadMultipart(profile, testArchiveName, local, false, uploadConfig, time.Now(), nil); err != nil {
				t.Fatal(err)
			}
			manifest, err := client.readManifest(profile, testArchiveName)
			if err != nil {
				t.Fatal(err)
			}
			partPath := fmt.Sprintf("/dav/backup/app/%s%s/%s/%s",
				testArchiveName, partsSuffix, manifest.SetID, manifest.Parts[0].Name)
			test.mutate(server, partPath)

			archives, err := client.List(profile)
			if err != nil {
				t.Fatal(err)
			}
			destination := t.TempDir() + "/" + testArchiveName
			err = client.Download(profile, archives[0], destination, nil)
			if err == nil {
				t.Fatal("Download() accepted a missing or corrupt part")
			}
			if _, statErr := os.Stat(destination); !os.IsNotExist(statErr) {
				t.Fatalf("failed download left destination behind: %v", statErr)
			}
		})
	}
}

func TestMultipartDownloadRetriesDroppedConnection(t *testing.T) {
	t.Parallel()
	server := newTestDAV(t, config.AuthBasic)
	defer server.Close()
	client, err := NewClient(server.config())
	if err != nil {
		t.Fatal(err)
	}
	uploadConfig := config.UploadConfig{PartSizeMiB: 2, Concurrency: 1, Retries: 1}
	client.ConfigureUpload(uploadConfig)
	profile := config.Profile{Name: "app", RemoteDir: "/app", MultipartUpload: true}
	data := bytes.Repeat([]byte("retry-download-"), 4096)
	if err := client.UploadMultipart(profile, testArchiveName, writeArchive(t, data), false,
		uploadConfig, time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	server.dropPartGET("part-000000", 1)
	archives, err := client.List(profile)
	if err != nil {
		t.Fatal(err)
	}
	destination := t.TempDir() + "/" + testArchiveName
	if err := client.Download(profile, archives[0], destination, nil); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("retried download differs from uploaded data")
	}
}

func TestMultipartOverwriteKeepsOldManifestUntilCommit(t *testing.T) {
	t.Parallel()
	server := newTestDAV(t, config.AuthBasic)
	defer server.Close()
	client, err := NewClient(server.config())
	if err != nil {
		t.Fatal(err)
	}
	uploadConfig := config.UploadConfig{PartSizeMiB: 1, Concurrency: 2, Retries: 0}
	client.ConfigureUpload(uploadConfig)
	profile := config.Profile{Name: "app", RemoteDir: "/app", MultipartUpload: true}
	firstData := bytes.Repeat([]byte("old-"), 1024*1024/3)
	if err := client.UploadMultipart(profile, testArchiveName, writeArchive(t, firstData), false,
		uploadConfig, time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	oldManifest, err := client.readManifest(profile, testArchiveName)
	if err != nil {
		t.Fatal(err)
	}
	oldParts := "/dav/backup/app/" + testArchiveName + partsSuffix + "/" + oldManifest.SetID + "/"
	server.watchManifest("/dav/backup/app/" + testArchiveName + manifestSuffix)

	secondData := bytes.Repeat([]byte("new-"), 2*1024*1024/3)
	if err := client.UploadMultipart(profile, testArchiveName, writeArchive(t, secondData), true,
		uploadConfig, time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	if !server.manifestWasVisibleDuringPartPut() {
		t.Fatal("old manifest disappeared before the new multipart archive was committed")
	}
	newManifest, err := client.readManifest(profile, testArchiveName)
	if err != nil {
		t.Fatal(err)
	}
	if newManifest.SetID == oldManifest.SetID {
		t.Fatal("overwrite reused the old set_id")
	}
	if server.hasPrefix(oldParts) {
		t.Fatalf("old part set was not cleaned up after commit: %v", server.filesWithPrefix(oldParts))
	}
}

func writeArchive(t *testing.T, data []byte) string {
	t.Helper()
	name := t.TempDir() + "/" + testArchiveName
	if err := os.WriteFile(name, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return name
}
