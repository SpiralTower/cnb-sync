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
  cnb-sync --resume [profile]
  cnb-sync --list [profile]
  cnb-sync --download [profile] [--merge] [--yes]
  cnb-sync --config=profiles
  cnb-sync --config=settings
  cnb-sync --update
  cnb-sync --help
  cnb-sync --version

Creates age-encrypted tar.gz backups and stores them on WebDAV.
--update downloads and verifies the latest GitHub release without requiring a configuration file.
An interactive startup checks GitHub Releases and defaults to [N] when an update is available.
Explicit commands and development builds do not check automatically.
No sudo is attempted; use an account that can write the installation directory.
Restart cnb-sync after a successful update.
--config=profiles edits backup profiles only.
--config=settings edits global settings and keeps profiles.
--resume continues the newest local multipart upload that is not complete.
--merge keeps unrelated entries outside the archive and replaces conflicting paths entirely.
Without --merge, restore follows the profile's replace, merge, or ask mode.
Profiles in ask mode prompt interactively; --yes and non-interactive runs use replace.
Replace mode deletes files outside the archive.
`)
	}
	return strings.TrimSpace(`
用法：
  cnb-sync
  cnb-sync --upload [备份项] [--yes]
  cnb-sync --resume [备份项]
  cnb-sync --list [备份项]
  cnb-sync --download [备份项] [--merge] [--yes]
  cnb-sync --config=profiles
  cnb-sync --config=settings
  cnb-sync --update
  cnb-sync --help
  cnb-sync --version

创建 age 加密 tar.gz 备份并存储到 WebDAV。
--update 从 GitHub Releases 下载并校验最新版本，不依赖配置文件。
交互式无参数启动会检查 GitHub Releases，发现新版时默认选择 [N]。
显式命令和开发构建不会自动检查。
不会自动使用 sudo；请使用对安装目录有写权限的身份运行。
更新成功后请重新启动 cnb-sync。
--config=profiles 仅编辑备份项。
--config=settings 仅更新全局配置并保留备份项。
--resume 续传最新的、尚未完成的本地分片上传。
--merge 保留未涉及的归档外条目，类型冲突路径按归档类型整体替换。
未指定 --merge 时使用该备份项的 replace、merge 或 ask 恢复方式。
备份项为 ask 时交互询问；--yes 和非交互运行使用 replace。
完整替换会删除归档外文件。
`)
}

func configHint(language string) string {
	return message(language,
		"请运行 cnb-sync --config=settings 更新全局配置，或 cnb-sync --config=profiles 编辑备份项。",
		"Run cnb-sync --config=settings for global settings or cnb-sync --config=profiles for backup profiles.")
}

func categoryLabel(language string) string {
	return message(language, "类别", "Category")
}

func noArchives(language, profile string) string {
	return message(language,
		fmt.Sprintf("备份项 %s 没有有效的加密归档。", profile),
		fmt.Sprintf("No valid encrypted archives exist for profile %s.", profile))
}
