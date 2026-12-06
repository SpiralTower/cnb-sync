package app

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/SpiralTower/cnb-sync/internal/config"
	"github.com/SpiralTower/cnb-sync/internal/update"
)

func (a *App) runUpdate() int {
	language := a.updateLanguage()
	if update.IsDevelopment(a.Version) {
		return a.updateFailure(language, developmentUpdateError(language))
	}
	current, latest, available, err := a.availableUpdate(language)
	if err != nil {
		return a.updateFailure(language, err)
	}
	if !available {
		a.terminal.printf(language, "当前已是最新版本：%s\n", "Already up to date: %s\n", current)
		return 0
	}

	a.terminal.printf(language,
		"发现新版本 %s（当前 %s）。更新来源：%s\n正在下载、校验并安装...\n",
		"New version %s is available (current: %s). Update source: %s\nDownloading, verifying, and installing...\n",
		latest, current, update.DefaultLatestURL)
	if err := a.Updater.Install(context.Background(), latest); err != nil {
		return a.updateFailure(language, err)
	}
	a.printUpdateComplete(language, latest)
	return 0
}

func (a *App) checkForUpdateOnStartup() (bool, int) {
	language := a.updateLanguage()
	fmt.Fprintf(a.Out, "cnb-sync %s\n", a.Version)
	if update.IsDevelopment(a.Version) {
		return false, 0
	}
	current, latest, available, err := a.availableUpdate(language)
	if err != nil {
		a.reportUpdateFailure(language, "检查更新失败", "Update check failed", err)
		return false, 0
	}
	if !available {
		a.terminal.printf(language, "已是最新版本：%s\n", "Already up to date: %s\n", current)
		return false, 0
	}
	return a.promptForUpdate(language, current, latest)
}

func (a *App) checkForUpdateInMenu(language string) (bool, int) {
	if update.IsDevelopment(a.Version) {
		a.reportUpdateFailure(language, "检查更新失败", "Update check failed", developmentUpdateError(language))
		return false, 0
	}
	current, latest, available, err := a.availableUpdate(language)
	if err != nil {
		a.reportUpdateFailure(language, "检查更新失败", "Update check failed", err)
		return false, 0
	}
	if !available {
		a.terminal.printf(language, "当前已是最新版本：%s\n", "Already up to date: %s\n", current)
		return false, 0
	}
	return a.promptForUpdate(language, current, latest)
}

func (a *App) promptForUpdate(language string, current, latest update.Version) (bool, int) {
	a.terminal.printf(language,
		"发现新版本 %s（当前 %s）。更新来源：%s\n",
		"New version %s is available (current: %s). Update source: %s\n",
		latest, current, update.DefaultLatestURL)
	install, err := a.terminal.confirm(language,
		"是否下载并安装此更新？成功后将退出程序。",
		"Download and install this update? The program exits after a successful update.",
		false)
	if err != nil {
		a.reportUpdateFailure(language, "更新失败", "Update failed", err)
		return false, 0
	}
	if !install {
		a.terminal.printf(language, "已跳过更新，继续使用 %s。\n", "Update skipped; continuing with %s.\n", current)
		return false, 0
	}

	a.terminal.printf(language,
		"正在下载、校验并安装...\n",
		"Downloading, verifying, and installing...\n")
	if err := a.Updater.Install(context.Background(), latest); err != nil {
		a.reportUpdateFailure(language, "更新失败", "Update failed", err)
		return false, 0
	}
	a.printUpdateComplete(language, latest)
	return true, 0
}

func (a *App) availableUpdate(language string) (update.Version, update.Version, bool, error) {
	current, err := update.ParseVersion(a.Version)
	if err != nil {
		return update.Version{}, update.Version{}, false, fmt.Errorf(message(language,
			"无法解析当前版本 %q", "cannot parse current version %q"), a.Version)
	}
	if a.Updater == nil {
		return update.Version{}, update.Version{}, false, errors.New(message(language,
			"更新组件不可用", "update service is unavailable"))
	}
	latest, err := a.Updater.Latest(context.Background())
	if err != nil {
		return update.Version{}, update.Version{}, false, err
	}
	return current, latest, latest.Compare(current) > 0, nil
}

func (a *App) updateLanguage() string {
	cfg, err := config.Load(a.ConfigPath)
	if err != nil {
		return config.LanguageChinese
	}
	return cfg.Language
}

func developmentUpdateError(language string) error {
	return errors.New(message(language,
		"开发构建不支持自动更新，请安装正式发行版本。",
		"development builds cannot update themselves; install a release build"))
}

func (a *App) printUpdateComplete(language string, version update.Version) {
	a.terminal.printf(language,
		"更新完成：%s\n请重新启动 cnb-sync。\n",
		"Update complete: %s\nRestart cnb-sync to use the new version.\n",
		version)
}

func (a *App) updateFailure(language string, err error) int {
	a.reportUpdateFailure(language, "更新失败", "Update failed", err)
	return 1
}

func (a *App) reportUpdateFailure(language, chineseAction, englishAction string, err error) {
	a.terminal.errorf(language, "%s：%v\n", "%s: %v\n",
		message(language, chineseAction, englishAction), sanitizeError(err))
	if errors.Is(err, os.ErrPermission) {
		a.terminal.errorf(language,
			"没有权限替换当前程序。请使用对安装目录有写权限的身份重新运行 cnb-sync --update。\n",
			"Permission denied while replacing cnb-sync. Run cnb-sync --update as a user who can write to the installation directory.\n")
	}
}
