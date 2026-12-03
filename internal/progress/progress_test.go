package progress

import (
	"bytes"
	"io"
	"strings"
	"testing"
)

func TestReporterCountsReaderAndWritesFinalProgress(t *testing.T) {
	t.Parallel()
	var output bytes.Buffer
	reporter := New(&output, 5, "Upload", false)
	reader := reporter.Reader(strings.NewReader("hello"))
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	reporter.Finish()
	if string(data) != "hello" {
		t.Fatalf("data = %q", data)
	}
	text := output.String()
	if !strings.Contains(text, "100.0%") || !strings.Contains(text, "5 B/5 B") {
		t.Fatalf("progress output = %q", text)
	}
}

func TestReporterFormatsUnknownTotal(t *testing.T) {
	t.Parallel()
	var output bytes.Buffer
	reporter := New(&output, 0, "Download", false)
	if _, err := reporter.Write([]byte("abc")); err != nil {
		t.Fatal(err)
	}
	reporter.Finish()
	if !strings.Contains(output.String(), "3 B/?") {
		t.Fatalf("progress output = %q", output.String())
	}
}

func TestReaderStaysSeekableAndResetsProgress(t *testing.T) {
	t.Parallel()
	reporter := New(io.Discard, 5, "Upload", false)
	reader := reporter.Reader(strings.NewReader("hello"))
	seeker, ok := reader.(io.Seeker)
	if !ok {
		t.Fatal("tracked seekable source no longer implements io.Seeker")
	}
	if _, err := io.ReadAll(reader); err != nil {
		t.Fatal(err)
	}
	position, err := seeker.Seek(0, io.SeekStart)
	if err != nil {
		t.Fatal(err)
	}
	if position != 0 {
		t.Fatalf("Seek() position = %d, want 0", position)
	}
	reporter.mu.Lock()
	done := reporter.done
	reporter.mu.Unlock()
	if done != 0 {
		t.Fatalf("progress after Seek() = %d, want 0", done)
	}
}

func TestFormatting(t *testing.T) {
	t.Parallel()
	if got := formatBytes(1536); got != "1.5 KiB" {
		t.Fatalf("formatBytes() = %q", got)
	}
}
