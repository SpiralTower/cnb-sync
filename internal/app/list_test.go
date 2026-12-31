package app

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SpiralTower/cnb-sync/internal/config"
)

func TestArchiveListUsesSizeUnitsAndKeepsNewestFirst(t *testing.T) {
	t.Parallel()
	server := newAppDAV(t)
	defer server.Close()
	const (
		newest = "app_20261206T120000Z.tar.gz.age"
		older  = "app_20261205T120000Z.tar.gz.age"
	)
	server.addArchive(newest, 322602422)
	server.addArchive(older, 287499011)

	base := t.TempDir()
	source := filepath.Join(base, "source", "app")
	mustAppMkdir(t, source, 0o755)
	configPath := filepath.Join(base, "config", "cnb-sync-conf.conf")
	cfg := config.Defaults()
	cfg.Language = config.LanguageChinese
	cfg.WebDAV = config.WebDAVConfig{
		BaseURL:    server.URL(),
		Username:   "user",
		Password:   "pass",
		Auth:       config.AuthBasic,
		RemoteRoot: "/backup",
	}
	cfg.Archive.Password = "archive-secret"
	cfg.Profiles = []config.Profile{{
		Name: "app", SourceDirs: []string{source}, RestoreMode: config.RestoreReplace, RemoteDir: "/app",
	}}
	if err := config.Save(configPath, cfg); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	application := New("test", strings.NewReader(""), &out, &errOut, false)
	application.ConfigPath = configPath
	if code := application.Run([]string{"--list", "app"}); code != 0 {
		t.Fatalf("list code = %d, stderr = %q", code, errOut.String())
	}

	output := out.String()
	newestIndex := strings.Index(output, newest)
	olderIndex := strings.Index(output, older)
	if newestIndex < 0 || olderIndex < 0 || newestIndex > olderIndex {
		t.Fatalf("archives are not listed newest first:\n%s", output)
	}
	if !strings.Contains(output, "307.7 MB") || !strings.Contains(output, "274.2 MB") {
		t.Fatalf("list output does not contain formatted sizes:\n%s", output)
	}
	if strings.Contains(output, "322602422") || strings.Contains(output, "287499011") {
		t.Fatalf("list output contains raw byte counts:\n%s", output)
	}

	dataRowWidth := -1
	lines := strings.Split(strings.TrimSpace(output), "\n")
	sizeColumn := displayWidth(lines[0][:strings.Index(lines[0], "大小")])
	for _, line := range lines {
		if strings.Contains(line, newest) || strings.Contains(line, older) {
			width := displayWidth(line)
			if dataRowWidth >= 0 && width != dataRowWidth {
				t.Fatalf("archive rows have different right edges: %d and %d\n%s", dataRowWidth, width, output)
			}
			dataRowWidth = width
			if strings.Contains(line, "307.7 MB") {
				got := displayWidth(line[:strings.Index(line, "307.7 MB")])
				if got != sizeColumn {
					t.Fatalf("size column starts at %d, want left-aligned column %d:\n%s", got, sizeColumn, output)
				}
			}
			if strings.Contains(line, "274.2 MB") {
				got := displayWidth(line[:strings.Index(line, "274.2 MB")])
				if got != sizeColumn {
					t.Fatalf("size column starts at %d, want left-aligned column %d:\n%s", got, sizeColumn, output)
				}
			}
		}
	}
}

func TestInteractiveArchiveSelectionUsesSizeUnits(t *testing.T) {
	t.Parallel()
	server := newAppDAV(t)
	defer server.Close()
	const (
		newest    = "app_20261206T120000Z.tar.gz.age"
		older     = "app_20261205T120000Z.tar.gz.age"
		bytesUnit = "app_20261204T120000Z.tar.gz.age"
		kilobytes = "app_20261203T120000Z.tar.gz.age"
		gigabytes = "app_20261202T120000Z.tar.gz.age"
	)
	server.addArchive(newest, 322602422)
	server.addArchive(older, 287499011)
	server.addArchive(bytesUnit, 1023)
	server.addArchive(kilobytes, 1536)
	server.addArchive(gigabytes, 1<<30)

	base := t.TempDir()
	source := filepath.Join(base, "source", "app")
	mustAppMkdir(t, source, 0o755)
	configPath := filepath.Join(base, "config", "cnb-sync-conf.conf")
	cfg := config.Defaults()
	cfg.Language = config.LanguageEnglish
	cfg.WebDAV = config.WebDAVConfig{
		BaseURL:    server.URL(),
		Username:   "user",
		Password:   "pass",
		Auth:       config.AuthBasic,
		RemoteRoot: "/backup",
	}
	cfg.Archive.Password = "archive-secret"
	cfg.Profiles = []config.Profile{{
		Name: "app", SourceDirs: []string{source}, RestoreMode: config.RestoreReplace, RemoteDir: "/app",
	}}
	if err := config.Save(configPath, cfg); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	application := New("test", strings.NewReader("1\nn\n"), &out, &errOut, true)
	application.ConfigPath = configPath
	if code := application.Run([]string{"--download", "app"}); code != 0 {
		t.Fatalf("download code = %d, stderr = %q", code, errOut.String())
	}

	output := out.String()
	if !strings.Contains(output, "1. "+newest) || !strings.Contains(output, "2. "+older) {
		t.Fatalf("archive selection is missing entries:\n%s", output)
	}
	if !strings.Contains(output, "307.7 MB") || !strings.Contains(output, "274.2 MB") ||
		!strings.Contains(output, "1023 B") || !strings.Contains(output, "1.5 KB") ||
		!strings.Contains(output, "1.0 GB") {
		t.Fatalf("archive selection does not contain formatted sizes:\n%s", output)
	}
	if strings.Contains(output, "322602422 B") || strings.Contains(output, "287499011 B") ||
		strings.Contains(output, "1536 B") || strings.Contains(output, "1073741824 B") {
		t.Fatalf("archive selection contains raw byte counts:\n%s", output)
	}
	if !strings.Contains(output, "Cancelled.") {
		t.Fatalf("archive selection did not reach cancellation:\n%s", output)
	}
}
