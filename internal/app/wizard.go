package app

import (
	"errors"
	"path/filepath"
	"strings"

	"github.com/SpiralTower/cnb-sync/internal/config"
)

func (a *App) runConfig() int {
	cfg, err := config.Load(a.ConfigPath)
	if err != nil {
		cfg = config.Defaults()
		if !config.IsMissing(err) {
			a.commandFailure(cfg.Language, err)
		}
	}
	return a.configure(&cfg)
}

func (a *App) configure(cfg *config.Config) int {
	language, err := a.chooseLanguage(cfg.Language)
	if err != nil {
		return a.commandFailure(cfg.Language, err)
	}
	cfg.Language = language

	if cfg.WebDAV.BaseURL, err = a.required(language, "WebDAV 地址", "WebDAV URL", cfg.WebDAV.BaseURL); err != nil {
		return a.commandFailure(language, err)
	}
	if cfg.WebDAV.Username, err = a.required(language, "WebDAV 用户名", "WebDAV username", cfg.WebDAV.Username); err != nil {
		return a.commandFailure(language, err)
	}
	if cfg.WebDAV.Password, err = a.terminal.secret(language, "WebDAV 密码", "WebDAV password", cfg.WebDAV.Password); err != nil {
		return a.commandFailure(language, err)
	}

	authDefault := 1
	if cfg.WebDAV.Auth == config.AuthDigest {
		authDefault = 2
	}
	a.terminal.printf(language, "认证方式：1. Basic  2. Digest\n", "Authentication: 1. Basic  2. Digest\n")
	authChoice, err := a.terminal.choose(language, "认证方式", "Authentication", 2, authDefault)
	if err != nil {
		return a.commandFailure(language, err)
	}
	if authChoice == 2 {
		cfg.WebDAV.Auth = config.AuthDigest
	} else {
		cfg.WebDAV.Auth = config.AuthBasic
	}

	if cfg.WebDAV.RemoteRoot, err = a.required(language, "WebDAV 远端根目录", "WebDAV remote root", cfg.WebDAV.RemoteRoot); err != nil {
		return a.commandFailure(language, err)
	}
	if cfg.WebDAV.InsecureSkipVerify, err = a.terminal.confirm(language,
		"跳过 HTTPS 证书校验？", "Skip HTTPS certificate verification?", cfg.WebDAV.InsecureSkipVerify); err != nil {
		return a.commandFailure(language, err)
	}
	cfg.WebDAV.CAFile, err = a.terminal.prompt(language, "自建 CA 文件（可留空）", "Custom CA file (optional)", cfg.WebDAV.CAFile)
	if err != nil {
		return a.commandFailure(language, err)
	}
	if cfg.Storage.TempDir, err = a.required(language, "本地暂存目录", "Local temporary directory", cfg.Storage.TempDir); err != nil {
		return a.commandFailure(language, err)
	}
	if cfg.Archive.Password, err = a.terminal.secret(language, "默认归档密码", "Default archive password", cfg.Archive.Password); err != nil {
		return a.commandFailure(language, err)
	}
	modeDefault := 3
	switch cfg.RestoreMode {
	case config.RestoreReplace:
		modeDefault = 1
	case config.RestoreMerge:
		modeDefault = 2
	}
	a.terminal.printf(language,
		"默认恢复方式：1. 完整替换  2. 合并覆盖  3. 每次询问\n",
		"Default restore mode: 1. Replace  2. Merge  3. Ask each time\n")
	modeChoice, err := a.terminal.choose(language, "默认恢复方式", "Default restore mode", 3, modeDefault)
	if err != nil {
		return a.commandFailure(language, err)
	}
	switch modeChoice {
	case 1:
		cfg.RestoreMode = config.RestoreReplace
	case 2:
		cfg.RestoreMode = config.RestoreMerge
	default:
		cfg.RestoreMode = config.RestoreAsk
	}

	if code := a.editProfiles(cfg); code != 0 {
		return code
	}
	cfg.Normalize()
	if err := config.Save(a.ConfigPath, *cfg); err != nil {
		return a.commandFailure(language, err)
	}
	a.terminal.printf(language, "配置已保存：%s\n", "Configuration saved: %s\n", a.ConfigPath)
	return 0
}

func (a *App) chooseLanguage(defaultLanguage string) (string, error) {
	if defaultLanguage == "" {
		defaultLanguage = config.LanguageChinese
	}
	language := defaultLanguage
	a.terminal.printf(language, "请选择语言：1. 中文  2. English\n", "Select language: 1. 中文  2. English\n")
	defaultChoice := 1
	if defaultLanguage == config.LanguageEnglish {
		defaultChoice = 2
	}
	choice, err := a.terminal.choose(language, "语言", "Language", 2, defaultChoice)
	if err != nil {
		return "", err
	}
	if choice == 2 {
		return config.LanguageEnglish, nil
	}
	return config.LanguageChinese, nil
}

func (a *App) required(language, chinese, english, current string) (string, error) {
	for {
		value, err := a.terminal.prompt(language, chinese, english, current)
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(value) != "" {
			return value, nil
		}
		a.terminal.errorf(language, "该项不能为空。\n", "This value is required.\n")
	}
}

func (a *App) editProfiles(cfg *config.Config) int {
	language := cfg.Language
	for {
		a.terminal.printf(language, "\n备份项：\n", "\nProfiles:\n")
		if len(cfg.Profiles) == 0 {
			a.terminal.printf(language, "（无）\n", "(none)\n")
		}
		for index, profile := range cfg.Profiles {
			a.terminal.printf("%d. %s -> %s %s\n", "%d. %s -> %s %s\n", "%d. %s -> %s %s\n",
				index+1, profile.Name, profile.SourceDir, profile.RemoteDir)
		}
		a.terminal.printf(language, "1. 添加  2. 编辑  3. 删除  4. 完成\n", "1. Add  2. Edit  3. Delete  4. Finish\n")
		choice, err := a.terminal.choose(language, "操作", "Action", 4, 4)
		if err != nil {
			return a.commandFailure(language, err)
		}
		switch choice {
		case 1:
			profile, err := a.promptProfile(language, config.Profile{})
			if err != nil {
				return a.commandFailure(language, err)
			}
			cfg.Profiles = append(cfg.Profiles, profile)
		case 2:
			if len(cfg.Profiles) == 0 {
				a.terminal.errorf(language, "没有可编辑的备份项。\n", "There are no profiles to edit.\n")
				continue
			}
			index, err := a.terminal.choose(language, "备份项序号", "Profile number", len(cfg.Profiles), 1)
			if err != nil {
				return a.commandFailure(language, err)
			}
			profile, err := a.promptProfile(language, cfg.Profiles[index-1])
			if err != nil {
				return a.commandFailure(language, err)
			}
			cfg.Profiles[index-1] = profile
		case 3:
			if len(cfg.Profiles) == 0 {
				a.terminal.errorf(language, "没有可删除的备份项。\n", "There are no profiles to delete.\n")
				continue
			}
			index, err := a.terminal.choose(language, "备份项序号", "Profile number", len(cfg.Profiles), 1)
			if err != nil {
				return a.commandFailure(language, err)
			}
			cfg.Profiles = append(cfg.Profiles[:index-1], cfg.Profiles[index:]...)
		case 4:
			if len(cfg.Profiles) == 0 {
				a.terminal.errorf(language, "至少需要一个备份项。\n", "At least one profile is required.\n")
				continue
			}
			return 0
		}
	}
}

func (a *App) promptProfile(language string, current config.Profile) (config.Profile, error) {
	var err error
	current.Name, err = a.required(language, "备份项名称", "Profile name", current.Name)
	if err != nil {
		return config.Profile{}, err
	}
	current.SourceDir, err = a.required(language, "源目录（绝对路径）", "Source directory (absolute path)", current.SourceDir)
	if err != nil {
		return config.Profile{}, err
	}
	defaultRemote := current.RemoteDir
	if defaultRemote == "" {
		defaultRemote = "/" + current.Name
	}
	current.RemoteDir, err = a.required(language, "远端目录", "Remote directory", defaultRemote)
	if err != nil {
		return config.Profile{}, err
	}
	current.Password, err = a.terminal.secret(language, "备份项独立密码（可留空）", "Profile-specific password (optional)", current.Password)
	if err != nil {
		return config.Profile{}, err
	}

	profileCopy := current
	profileCopy.SourceDir = filepath.Clean(profileCopy.SourceDir)
	if !filepath.IsAbs(profileCopy.SourceDir) || profileCopy.SourceDir == "/" {
		return config.Profile{}, errors.New(message(language,
			"源目录必须是绝对路径且不能是 /", "source directory must be absolute and cannot be /"))
	}
	return current, nil
}
