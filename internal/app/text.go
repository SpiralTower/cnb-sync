package app

import (
	"fmt"
	"strings"
)

func message(language, chinese, english string) string {
	if language == "en-US" {
		return english
	}
	return chinese
}

func helpText(language string) string {
	if language == "en-US" {
		return strings.TrimSpace(`
Usage:
  cnb-sync
  cnb-sync --upload [profile] [--yes]
  cnb-sync --list [profile]
  cnb-sync --download [profile] [--yes]
  cnb-sync --config
  cnb-sync --help
  cnb-sync --version

Creates age-encrypted tar.gz backups and stores them on WebDAV.
`)
	}
	return strings.TrimSpace(`
用法：
  cnb-sync
  cnb-sync --upload [备份项] [--yes]
  cnb-sync --list [备份项]
  cnb-sync --download [备份项] [--yes]
  cnb-sync --config
  cnb-sync --help
  cnb-sync --version

创建 age 加密 tar.gz 备份并存储到 WebDAV。
`)
}

func configHint(language string) string {
	return message(language,
		"请运行 cnb-sync --config 创建或修复配置。",
		"Run cnb-sync --config to create or repair the configuration.")
}

func categoryLabel(language string) string {
	return message(language, "类别", "Category")
}

func noArchives(language, profile string) string {
	return message(language,
		fmt.Sprintf("备份项 %s 没有有效的加密归档。", profile),
		fmt.Sprintf("No valid encrypted archives exist for profile %s.", profile))
}
