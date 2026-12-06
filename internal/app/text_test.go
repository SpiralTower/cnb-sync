package app

import (
	"strings"
	"testing"
)

func TestFormatArchiveSize(t *testing.T) {
	t.Parallel()
	tests := []struct {
		size int64
		want string
	}{
		{size: 0, want: "0 B"},
		{size: 1023, want: "1023 B"},
		{size: 1024, want: "1.0 KB"},
		{size: 1536, want: "1.5 KB"},
		{size: 1 << 20, want: "1.0 MB"},
		{size: 1 << 30, want: "1.0 GB"},
		{size: 3 << 30, want: "3.0 GB"},
		{size: 322602422, want: "307.7 MB"},
		{size: 287499011, want: "274.2 MB"},
	}
	for _, test := range tests {
		t.Run(test.want, func(t *testing.T) {
			t.Parallel()
			if got := formatArchiveSize(test.size); got != test.want {
				t.Fatalf("formatArchiveSize(%d) = %q, want %q", test.size, got, test.want)
			}
		})
	}
}

func TestDisplayWidth(t *testing.T) {
	t.Parallel()
	tests := []struct {
		text string
		want int
	}{
		{text: "abc", want: 3},
		{text: "文件", want: 4},
		{text: "A（B）", want: 6},
		{text: "e\u0301", want: 1},
		{text: "\t", want: 0},
	}
	for _, test := range tests {
		if got := displayWidth(test.text); got != test.want {
			t.Errorf("displayWidth(%q) = %d, want %d", test.text, got, test.want)
		}
	}
}

func TestRenderTableAlignsChineseHeadersAndLongFileNames(t *testing.T) {
	t.Parallel()
	const longName = "app_20261206T101112Z_backup_with_a_long_name.tar.gz.age"
	headers := []string{"文件", "类别", "归档时间（UTC）", "大小"}
	rows := [][]string{
		{"app_20261203T080910Z.tar.gz.age", "app", "2026-12-03 08:09:10", "307.7 MB"},
		{longName, "app", "2026-12-06 10:11:12", "274.2 MB"},
		{"app_20261201T010203Z.tar.gz.age", "app", "2026-12-01 01:02:03", "1023 B"},
	}
	alignments := []tableAlignment{tableAlignLeft, tableAlignLeft, tableAlignLeft, tableAlignRight}

	wantLines := []string{
		"文件" + strings.Repeat(" ", 53) + "类别  " + "归档时间（UTC）" + strings.Repeat(" ", 10) + "大小",
		"app_20261203T080910Z.tar.gz.age" + strings.Repeat(" ", 26) + "app   " + "2026-12-03 08:09:10  307.7 MB",
		longName + "  app   " + "2026-12-06 10:11:12  274.2 MB",
		"app_20261201T010203Z.tar.gz.age" + strings.Repeat(" ", 26) + "app   " + "2026-12-01 01:02:03    1023 B",
	}
	want := strings.Join(wantLines, "\n") + "\n"
	if got := renderTable(headers, rows, alignments); got != want {
		t.Fatalf("renderTable() =\n%q\nwant:\n%q", got, want)
	}
}

func TestRenderTableAlignsEnglishHeadersAndLongFileNames(t *testing.T) {
	t.Parallel()
	const longName = "app_20261206T101112Z_backup_with_a_long_name.tar.gz.age"
	headers := []string{"File", "Category", "Archive time (UTC)", "Size"}
	rows := [][]string{
		{"app_20261203T080910Z.tar.gz.age", "app", "2026-12-03 08:09:10", "307.7 MB"},
		{longName, "app", "2026-12-06 10:11:12", "274.2 MB"},
		{"app_20261201T010203Z.tar.gz.age", "app", "2026-12-01 01:02:03", "1023 B"},
	}
	alignments := []tableAlignment{tableAlignLeft, tableAlignLeft, tableAlignLeft, tableAlignRight}

	wantLines := []string{
		"File" + strings.Repeat(" ", 53) + "Category  " + "Archive time (UTC)" + strings.Repeat(" ", 7) + "Size",
		"app_20261203T080910Z.tar.gz.age" + strings.Repeat(" ", 26) + "app       2026-12-03 08:09:10  307.7 MB",
		longName + "  app       2026-12-06 10:11:12  274.2 MB",
		"app_20261201T010203Z.tar.gz.age" + strings.Repeat(" ", 26) + "app       2026-12-01 01:02:03    1023 B",
	}
	want := strings.Join(wantLines, "\n") + "\n"
	if got := renderTable(headers, rows, alignments); got != want {
		t.Fatalf("renderTable() =\n%q\nwant:\n%q", got, want)
	}
}

func TestRenderTableRightAlignsSizeColumn(t *testing.T) {
	t.Parallel()
	headers := []string{"File", "Size"}
	rows := [][]string{
		{"a", "1.0 KB"},
		{"longer-file", "307.7 MB"},
	}
	want := strings.Join([]string{
		"File" + strings.Repeat(" ", 13) + "Size",
		"a" + strings.Repeat(" ", 14) + "1.0 KB",
		"longer-file  307.7 MB",
	}, "\n") + "\n"
	if got := renderTable(headers, rows, []tableAlignment{tableAlignLeft, tableAlignRight}); got != want {
		t.Fatalf("renderTable() =\n%q\nwant:\n%q", got, want)
	}
}
