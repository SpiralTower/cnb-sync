package progress

import (
	"bytes"
	"fmt"
	"io"
	"sync"
	"time"
)

type Reporter struct {
	writer      io.Writer
	total       int64
	label       string
	interactive bool
	start       time.Time
	last        time.Time
	done        int64
	parts       map[string]int64
	finished    bool
	mu          sync.Mutex
}

func New(writer io.Writer, total int64, label string, interactive bool) *Reporter {
	now := time.Now()
	return &Reporter{
		writer:      writer,
		total:       total,
		label:       label,
		interactive: interactive,
		start:       now,
		last:        now.Add(-time.Hour),
		parts:       make(map[string]int64),
	}
}

func (r *Reporter) Reader(source io.Reader) io.Reader {
	tracked := &reader{source: source, reporter: r}
	if seeker, ok := source.(io.Seeker); ok {
		return &seekableReader{reader: tracked, source: seeker}
	}
	return tracked
}

// PartReader tracks one concurrent transfer. Seeking resets only this part's
// contribution so retries do not count bytes twice.
func (r *Reporter) PartReader(part string, source io.Reader) io.Reader {
	tracked := &partReader{source: source, reporter: r, part: part}
	if seeker, ok := source.(io.Seeker); ok {
		return &seekablePartReader{partReader: tracked, source: seeker}
	}
	return tracked
}

// SetPartProgress records the current position of a part. It is useful for
// restoring progress after a retry or for counting parts skipped by --resume.
func (r *Reporter) SetPartProgress(part string, done int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if done < 0 {
		done = 0
	}
	previous := r.parts[part]
	r.parts[part] = done
	r.done += done - previous
}

func (r *Reporter) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.done += int64(len(p))
	r.render()
	return len(p), nil
}

func (r *Reporter) Finish() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.finished {
		return
	}
	r.finished = true
	r.render()
	if r.interactive {
		fmt.Fprintln(r.writer)
	}
}

func (r *Reporter) render() {
	now := time.Now()
	interval := time.Second
	if r.interactive {
		interval = 100 * time.Millisecond
	}
	if !r.finished && now.Sub(r.last) < interval {
		return
	}
	r.last = now

	elapsed := now.Sub(r.start).Seconds()
	speed := float64(r.done)
	if elapsed > 0 {
		speed /= elapsed
	}
	percent := 100.0
	eta := "00:00"
	if r.total <= 0 {
		percent = 0
		eta = "--:--"
	} else {
		percent = float64(r.done) * 100 / float64(r.total)
		if percent > 100 {
			percent = 100
		}
		if speed > 0 && r.done < r.total {
			eta = formatDuration(time.Duration(float64(r.total-r.done)/speed) * time.Second)
		}
	}
	total := formatBytes(r.total)
	if r.total <= 0 {
		total = "?"
	}

	var line bytes.Buffer
	if r.interactive {
		line.WriteString("\r")
	} else {
		line.WriteString(r.label)
		line.WriteString(": ")
	}
	fmt.Fprintf(&line, "%5.1f%% (%s/%s) %s/s ETA %s", percent, formatBytes(r.done), total, formatBytes(int64(speed)), eta)
	if !r.interactive {
		line.WriteByte('\n')
	}
	_, _ = r.writer.Write(line.Bytes())
}

type reader struct {
	source   io.Reader
	reporter *Reporter
}

func (r *reader) Read(p []byte) (int, error) {
	n, err := r.source.Read(p)
	if n > 0 {
		_, _ = r.reporter.Write(p[:n])
	}
	return n, err
}

type seekableReader struct {
	*reader
	source io.Seeker
}

type partReader struct {
	source   io.Reader
	reporter *Reporter
	part     string
}

func (r *partReader) Read(p []byte) (int, error) {
	n, err := r.source.Read(p)
	if n > 0 {
		r.reporter.mu.Lock()
		r.reporter.parts[r.part] += int64(n)
		r.reporter.done += int64(n)
		r.reporter.render()
		r.reporter.mu.Unlock()
	}
	return n, err
}

type seekablePartReader struct {
	*partReader
	source io.Seeker
}

func (r *seekablePartReader) Seek(offset int64, whence int) (int64, error) {
	position, err := r.source.Seek(offset, whence)
	if err == nil {
		r.reporter.SetPartProgress(r.part, position)
	}
	return position, err
}

// Seek preserves retry support in upload clients and resets progress so a
// replayed request is not counted twice.
func (r *seekableReader) Seek(offset int64, whence int) (int64, error) {
	position, err := r.source.Seek(offset, whence)
	if err == nil {
		r.reporter.setDone(position)
	}
	return position, err
}

func (r *Reporter) setDone(done int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if done >= 0 {
		r.done = done
	}
}

func formatBytes(value int64) string {
	const unit = 1024
	if value < unit {
		return fmt.Sprintf("%d B", value)
	}
	div, exp := int64(unit), 0
	for n := value / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(value)/float64(div), "KMGTPE"[exp])
}

func formatDuration(duration time.Duration) string {
	if duration < 0 {
		duration = 0
	}
	totalSeconds := int(duration.Round(time.Second).Seconds())
	hours := totalSeconds / 3600
	minutes := (totalSeconds % 3600) / 60
	seconds := totalSeconds % 60
	if hours > 0 {
		return fmt.Sprintf("%02d:%02d:%02d", hours, minutes, seconds)
	}
	return fmt.Sprintf("%02d:%02d", minutes, seconds)
}
