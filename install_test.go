package cnb_sync_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallerDownloadsVerifiesAndInstallsVersion(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	downloads := filepath.Join(base, "downloads")
	if err := os.Mkdir(downloads, 0o755); err != nil {
		t.Fatal(err)
	}
	asset := "cnb-sync-linux-amd64"
	payload := []byte("#!/bin/sh\necho test-binary\n")
	writeInstallerFixture(t, filepath.Join(downloads, asset), payload)
	checksum := sha256File(t, filepath.Join(downloads, asset))
	writeInstallerFixture(t, filepath.Join(downloads, "checksums.txt"), []byte(checksum+"  "+asset+"\n"))

	bin := fakeInstallerBin(t, base, "amd64")
	installDir := filepath.Join(base, "bin")
	urlLog := filepath.Join(base, "urls.log")
	script := installerPath(t)
	cmd := exec.Command("bash", script, "--version", "1.2.3")
	cmd.Env = append(os.Environ(),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"FAKE_DOWNLOAD_DIR="+downloads,
		"FAKE_URL_LOG="+urlLog,
		"CNB_SYNC_RELEASE_BASE_URL=https://releases.example.test/project",
		"CNB_SYNC_INSTALL_DIR="+installDir,
	)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("installer failed: %v\n%s", err, output)
	}
	installed := filepath.Join(installDir, "cnb-sync")
	got, err := os.ReadFile(installed)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(payload) {
		t.Fatalf("installed payload = %q", got)
	}
	info, err := os.Stat(installed)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("installed mode = %o", info.Mode().Perm())
	}
	urls, err := os.ReadFile(urlLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(urls), "/download/v1.2.3/"+asset) {
		t.Fatalf("download URLs = %q", urls)
	}
}

func TestInstallerLatestArm64SelectsCorrectAsset(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	downloads := filepath.Join(base, "downloads")
	if err := os.Mkdir(downloads, 0o755); err != nil {
		t.Fatal(err)
	}
	asset := "cnb-sync-linux-arm64"
	writeInstallerFixture(t, filepath.Join(downloads, asset), []byte("arm64-binary"))
	checksum := sha256File(t, filepath.Join(downloads, asset))
	writeInstallerFixture(t, filepath.Join(downloads, "checksums.txt"), []byte(checksum+" *"+asset+"\n"))
	bin := fakeInstallerBin(t, base, "aarch64")
	urlLog := filepath.Join(base, "urls.log")
	installDir := filepath.Join(base, "bin")
	cmd := exec.Command("bash", installerPath(t))
	cmd.Env = append(os.Environ(),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"FAKE_DOWNLOAD_DIR="+downloads,
		"FAKE_URL_LOG="+urlLog,
		"CNB_SYNC_RELEASE_BASE_URL=https://releases.example.test/project",
		"CNB_SYNC_INSTALL_DIR="+installDir,
	)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("installer failed: %v\n%s", err, output)
	}
	urls, err := os.ReadFile(urlLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(urls), "/latest/download/"+asset) {
		t.Fatalf("download URLs = %q", urls)
	}
}

func TestInstallerChecksumFailureCleansTemporaryDirectory(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	downloads := filepath.Join(base, "downloads")
	if err := os.Mkdir(downloads, 0o755); err != nil {
		t.Fatal(err)
	}
	asset := "cnb-sync-linux-amd64"
	writeInstallerFixture(t, filepath.Join(downloads, asset), []byte("tampered"))
	writeInstallerFixture(t, filepath.Join(downloads, "checksums.txt"), []byte(strings.Repeat("0", 64)+"  "+asset+"\n"))
	bin := fakeInstallerBin(t, base, "x86_64")
	installDir := filepath.Join(base, "bin")
	tempRoot := filepath.Join(base, "tmp")
	if err := os.Mkdir(tempRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", installerPath(t))
	cmd.Env = append(os.Environ(),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"FAKE_DOWNLOAD_DIR="+downloads,
		"FAKE_URL_LOG="+filepath.Join(base, "urls.log"),
		"CNB_SYNC_RELEASE_BASE_URL=https://releases.example.test/project",
		"CNB_SYNC_INSTALL_DIR="+installDir,
		"TMPDIR="+tempRoot,
	)
	if output, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("installer succeeded with bad checksum\n%s", output)
	}
	entries, err := os.ReadDir(tempRoot)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("temporary directory was not cleaned: %v", entries)
	}
	if _, err := os.Stat(filepath.Join(installDir, "cnb-sync")); !os.IsNotExist(err) {
		t.Fatalf("binary was installed despite checksum failure: %v", err)
	}
}

func TestInstallerRejectsUnsupportedArchitecture(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	bin := fakeInstallerBin(t, base, "riscv64")
	cmd := exec.Command("bash", installerPath(t))
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if output, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(output), "unsupported architecture") {
		t.Fatalf("installer result: err=%v output=%s", err, output)
	}
}

func TestREADMEInstallerUsesHTTPS(t *testing.T) {
	t.Parallel()
	content, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	const secureCommand = "bash <(curl -fsSL https://raw.githubusercontent.com/SpiralTower/cnb-sync/main/install.sh)"
	if !strings.Contains(string(content), secureCommand) {
		t.Fatalf("README installer command does not use HTTPS")
	}
}

func fakeInstallerBin(t *testing.T, base, machine string) string {
	t.Helper()
	bin := filepath.Join(base, "fake-bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	uname := "#!/bin/sh\ncase \"$1\" in\n  -s) echo Linux ;;\n  -m) echo " + machine + " ;;\n  *) echo Linux ;;\nesac\n"
	curl := `#!/bin/sh
url=""
out=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    -o)
      out="$2"
      shift 2
      ;;
    -*)
      shift
      ;;
    *)
      url="$1"
      shift
      ;;
  esac
done
printf '%s\n' "$url" >> "$FAKE_URL_LOG"
asset="${url##*/}"
cp "$FAKE_DOWNLOAD_DIR/$asset" "$out"
`
	writeInstallerFixture(t, filepath.Join(bin, "uname"), []byte(uname))
	writeInstallerFixture(t, filepath.Join(bin, "curl"), []byte(curl))
	return bin
}

func installerPath(t *testing.T) string {
	t.Helper()
	path, err := filepath.Abs("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func sha256File(t *testing.T, path string) string {
	t.Helper()
	output, err := exec.Command("sha256sum", path).Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(output))[0]
}

func writeInstallerFixture(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o755); err != nil {
		t.Fatal(err)
	}
}
