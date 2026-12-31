package app

import (
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/SpiralTower/cnb-sync/internal/config"
)

func (a *App) runConfig(section string) int {
	cfg, err := config.Load(a.ConfigPath)
	missing := config.IsMissing(err)
	if err != nil {
		cfg = config.Defaults()
		if !missing {
			return a.commandFailure(cfg.Language, err)
		}
	}
	language, err := a.ensureLanguage(&cfg, true)
	if err != nil {
		return a.commandFailure(cfg.Language, err)
	}
	cfg.Language = language

	if missing {
		return a.initializeConfiguration(&cfg)
	}
	switch section {
	case configSectionProfiles:
		return a.configureProfiles(&cfg)
	case configSectionSettings:
		return a.configureSettings(&cfg)
	default:
		return a.commandFailure(cfg.Language, fmt.Errorf("unsupported config section %q", section))
	}
}

func (a *App) configureProfiles(cfg *config.Config) int {
	if err := a.editProfiles(cfg); err != nil {
		return a.commandFailure(cfg.Language, err)
	}
	return a.saveConfiguration(cfg)
}

func (a *App) configureSettings(cfg *config.Config) int {
	if err := a.promptSettings(cfg); err != nil {
		return a.commandFailure(cfg.Language, err)
	}
	return a.saveConfiguration(cfg)
}

func (a *App) initializeConfiguration(cfg *config.Config) int {
	if err := a.promptSettings(cfg); err != nil {
		return a.commandFailure(cfg.Language, err)
	}
	if err := a.editProfiles(cfg); err != nil {
		return a.commandFailure(cfg.Language, err)
	}
	return a.saveConfiguration(cfg)
}

func (a *App) promptSettings(cfg *config.Config) error {
	language := cfg.Language
	var err error
	if cfg.WebDAV.BaseURL, err = a.required(language, "WebDAV 地址", "WebDAV URL", cfg.WebDAV.BaseURL); err != nil {
		return err
	}
	if cfg.WebDAV.Username, err = a.required(language, "WebDAV 用户名", "WebDAV username", cfg.WebDAV.Username); err != nil {
		return err
	}
	if cfg.WebDAV.Password, err = a.terminal.secret(language, "WebDAV 密码", "WebDAV password", cfg.WebDAV.Password); err != nil {
		return err
	}

	authDefault := 1
	if cfg.WebDAV.Auth == config.AuthDigest {
		authDefault = 2
	}
	a.terminal.printf(language, "认证方式：1. Basic  2. Digest\n", "Authentication: 1. Basic  2. Digest\n")
	authChoice, err := a.terminal.choose(language, "认证方式", "Authentication", 2, authDefault)
	if err != nil {
		return err
	}
	if authChoice == 2 {
		cfg.WebDAV.Auth = config.AuthDigest
	} else {
		cfg.WebDAV.Auth = config.AuthBasic
	}

	if cfg.WebDAV.RemoteRoot, err = a.required(language, "WebDAV 远端根目录", "WebDAV remote root", cfg.WebDAV.RemoteRoot); err != nil {
		return err
	}
	if cfg.WebDAV.InsecureSkipVerify, err = a.terminal.confirm(language,
		"跳过 HTTPS 证书校验？", "Skip HTTPS certificate verification?", cfg.WebDAV.InsecureSkipVerify); err != nil {
		return err
	}
	cfg.WebDAV.CAFile, err = a.terminal.prompt(language, "自建 CA 文件（可留空）", "Custom CA file (optional)", cfg.WebDAV.CAFile)
	if err != nil {
		return err
	}
	if cfg.Storage.TempDir, err = a.required(language, "本地暂存目录", "Local temporary directory", cfg.Storage.TempDir); err != nil {
		return err
	}
	if cfg.Upload.PartSizeMiB, err = a.uploadInteger(language,
		"分片大小（MiB）", "Part size (MiB)", cfg.Upload.PartSizeMiB, 1); err != nil {
		return err
	}
	a.terminal.printf(language, "上传并发数：1–8\n", "Upload concurrency: 1-8\n")
	concurrency, err := a.terminal.chooseRange(language, "上传并发数", "Upload concurrency", 1, 8, cfg.Upload.Concurrency)
	if err != nil {
		return err
	}
	cfg.Upload.Concurrency = concurrency
	retries, err := a.uploadInteger(language,
		"失败重试次数", "Failure retries", int64(cfg.Upload.Retries), 0)
	if err != nil {
		return err
	}
	cfg.Upload.Retries = int(retries)
	if cfg.Archive.Password, err = a.terminal.secret(language, "默认归档密码", "Default archive password", cfg.Archive.Password); err != nil {
		return err
	}
	return nil
}

func (a *App) saveConfiguration(cfg *config.Config) int {
	language := cfg.Language
	cfg.Normalize()
	if err := config.Save(a.ConfigPath, *cfg); err != nil {
		return a.commandFailure(language, err)
	}
	saved, err := config.Load(a.ConfigPath)
	if err != nil {
		return a.configFailure(language, err)
	}
	*cfg = saved
	a.terminal.printf(language, "配置已保存：%s\n", "Configuration saved: %s\n", a.ConfigPath)
	return 0
}

func (a *App) ensureLanguage(cfg *config.Config, persist bool) (string, error) {
	if cfg.LanguageConfigured() {
		return cfg.Language, nil
	}
	language := config.LanguageChinese
	if a.TTY {
		chosen, err := a.chooseLanguage(cfg.Language)
		if err != nil {
			return "", err
		}
		language = chosen
	}
	cfg.Language = language
	if persist && a.TTY {
		if err := config.Save(a.ConfigPath, *cfg); err != nil {
			return "", err
		}
		saved, err := config.Load(a.ConfigPath)
		if err != nil {
			return "", err
		}
		*cfg = saved
	}
	return language, nil
}

func (a *App) switchLanguage(cfg *config.Config) (string, error) {
	language, err := a.chooseLanguage(cfg.Language)
	if err != nil {
		return "", err
	}
	cfg.Language = language
	if err := config.Save(a.ConfigPath, *cfg); err != nil {
		return "", err
	}
	saved, err := config.Load(a.ConfigPath)
	if err != nil {
		return "", err
	}
	*cfg = saved
	a.terminal.printf(language, "语言已切换。\n", "Language switched.\n")
	return language, nil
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

func (a *App) editProfiles(cfg *config.Config) error {
	language := cfg.Language
	for {
		a.terminal.printf(language, "\n备份项：\n", "\nProfiles:\n")
		if len(cfg.Profiles) == 0 {
			a.terminal.printf(language, "（无）\n", "(none)\n")
		}
		for index, profile := range cfg.Profiles {
			a.terminal.printf(language,
				"%d. %s\n   源目录：%s\n   远端 WebDAV 目录：%s\n",
				"%d. %s\n   Source directory: %s\n   Remote WebDAV directory: %s\n",
				index+1, profile.Name, strings.Join(profile.SourceDirs, ", "), profile.RemoteDir)
		}
		a.terminal.printf(language, "1. 添加  2. 编辑  3. 删除  4. 完成\n", "1. Add  2. Edit  3. Delete  4. Finish\n")
		choice, err := a.terminal.choose(language, "操作", "Action", 4, 4)
		if err != nil {
			return err
		}
		switch choice {
		case 1:
			profile, err := a.promptProfile(language, config.Profile{})
			if err != nil {
				return err
			}
			cfg.Profiles = append(cfg.Profiles, profile)
		case 2:
			if len(cfg.Profiles) == 0 {
				a.terminal.errorf(language, "没有可编辑的备份项。\n", "There are no profiles to edit.\n")
				continue
			}
			index, err := a.terminal.choose(language, "备份项序号", "Profile number", len(cfg.Profiles), 1)
			if err != nil {
				return err
			}
			profile, err := a.promptProfile(language, cfg.Profiles[index-1])
			if err != nil {
				return err
			}
			cfg.Profiles[index-1] = profile
		case 3:
			if len(cfg.Profiles) == 0 {
				a.terminal.errorf(language, "没有可删除的备份项。\n", "There are no profiles to delete.\n")
				continue
			}
			index, err := a.terminal.choose(language, "备份项序号", "Profile number", len(cfg.Profiles), 1)
			if err != nil {
				return err
			}
			name := cfg.Profiles[index-1].Name
			deleteProfile, err := a.terminal.confirmDeletion(language, name)
			if err != nil {
				return err
			}
			if deleteProfile {
				cfg.Profiles = append(cfg.Profiles[:index-1], cfg.Profiles[index:]...)
			}
		case 4:
			if len(cfg.Profiles) == 0 {
				a.terminal.errorf(language, "至少需要一个备份项。\n", "At least one profile is required.\n")
				continue
			}
			return nil
		}
	}
}

func (a *App) promptProfile(language string, current config.Profile) (config.Profile, error) {
	var err error
	current.Name, err = a.required(language, "备份项名称", "Profile name", current.Name)
	if err != nil {
		return config.Profile{}, err
	}
	current.SourceDirs, err = a.promptSourceDirs(language, current.SourceDirs)
	if err != nil {
		return config.Profile{}, err
	}
	defaultRemote := current.RemoteDir
	if defaultRemote == "" {
		defaultRemote = "/" + current.Name
	}
	current.RemoteDir, err = a.required(language,
		"远端 WebDAV 目录", "Remote WebDAV directory", defaultRemote)
	if err != nil {
		return config.Profile{}, err
	}
	current.Password, err = a.terminal.secret(language, "备份项独立密码（可留空）", "Profile-specific password (optional)", current.Password)
	if err != nil {
		return config.Profile{}, err
	}
	current.MultipartUpload, err = a.terminal.confirm(language,
		"启用分片上传？", "Enable multipart upload?", current.MultipartUpload)
	if err != nil {
		return config.Profile{}, err
	}

	modeDefault := 4
	switch current.RestoreMode {
	case config.RestoreReplace:
		modeDefault = 1
	case config.RestoreMerge:
		modeDefault = 2
	case config.RestoreKeep:
		modeDefault = 3
	}
	a.terminal.printf(language,
		"该备份项恢复方式：1. 完整替换  2. 合并覆盖  3. 本地优先  4. 每次询问\n",
		"Restore mode for this profile: 1. Replace  2. Merge  3. Keep local files  4. Ask every time\n")
	modeChoice, err := a.terminal.choose(language, "恢复方式", "Restore mode", 4, modeDefault)
	if err != nil {
		return config.Profile{}, err
	}
	switch modeChoice {
	case 1:
		current.RestoreMode = config.RestoreReplace
	case 2:
		current.RestoreMode = config.RestoreMerge
	case 3:
		current.RestoreMode = config.RestoreKeep
	default:
		current.RestoreMode = config.RestoreAsk
	}
	current.RestoreOverrides, err = a.promptRestoreOverrides(
		language, current.SourceDirs, current.RestoreOverrides,
	)
	if err != nil {
		return config.Profile{}, err
	}
	return current, nil
}

func (a *App) uploadInteger(language, chinese, english string, current, minimum int64) (int64, error) {
	for {
		value, err := a.terminal.prompt(language, chinese, english, strconv.FormatInt(current, 10))
		if err != nil {
			return 0, err
		}
		number, err := strconv.ParseInt(value, 10, 64)
		if err == nil && number >= minimum {
			return number, nil
		}
		a.terminal.errorf(language, "请输入不小于 %d 的整数。\n", "Enter an integer no smaller than %d.\n", minimum)
	}
}

func (a *App) promptSourceDirs(language string, current []string) ([]string, error) {
	for {
		var result []string
		if len(current) > 0 {
			a.terminal.printf(language, "源目录 [%s]: ", "Source directories [%s]: ", strings.Join(current, ", "))
			value, err := a.terminal.readLine(language, "", "")
			if err != nil {
				return nil, err
			}
			if value == "" {
				return append([]string(nil), current...), nil
			}
			result = append(result, filepath.Clean(value))
		}

		a.terminal.printf(language, "继续逐行输入源目录，每行一个绝对路径，空行结束。\n",
			"Continue entering one absolute source directory per line. Finish with a blank line.\n")
		for {
			value, err := a.terminal.readLine(language, "源目录", "Source directory")
			if err != nil {
				return nil, err
			}
			if value == "" {
				if len(result) == 0 {
					a.terminal.errorf(language, "至少需要一个源目录。\n", "At least one source directory is required.\n")
					break
				}
				if err := validatePromptSourceDirs(language, result); err != nil {
					a.terminal.errorf(language, "%v\n", "%v\n", sanitizeError(err))
					break
				}
				return result, nil
			}
			result = append(result, filepath.Clean(value))
		}
	}
}

func (a *App) promptRestoreOverrides(
	language string,
	sourceDirs []string,
	current []config.RestoreOverride,
) ([]config.RestoreOverride, error) {
	rules := append([]config.RestoreOverride(nil), current...)
	for {
		a.terminal.printf(language, "\n特殊路径规则：\n", "\nSpecial path rules:\n")
		if len(rules) == 0 {
			a.terminal.printf(language, "（无）\n", "(none)\n")
		}
		for index, rule := range rules {
			a.terminal.printf("%d. %s -> %s\n", "%d. %s -> %s\n", "%d. %s -> %s\n",
				index+1, rule.Path, restoreModeLabel(language, rule.Mode))
		}
		a.terminal.printf(language,
			"1. 添加  2. 修改  3. 删除  4. 完成\n",
			"1. Add  2. Edit  3. Delete  4. Finish\n")
		choice, err := a.terminal.choose(language, "规则操作", "Rule action", 4, 4)
		if err != nil {
			return nil, err
		}
		switch choice {
		case 1:
			rule, err := a.promptRestoreOverride(language, sourceDirs, config.RestoreOverride{}, rules)
			if err != nil {
				return nil, err
			}
			rules = append(rules, rule)
		case 2:
			if len(rules) == 0 {
				a.terminal.errorf(language, "没有可修改的规则。\n", "There are no rules to edit.\n")
				continue
			}
			index, err := a.terminal.choose(language, "规则序号", "Rule number", len(rules), 1)
			if err != nil {
				return nil, err
			}
			others := append([]config.RestoreOverride(nil), rules[:index-1]...)
			others = append(others, rules[index:]...)
			rule, err := a.promptRestoreOverride(language, sourceDirs, rules[index-1], others)
			if err != nil {
				return nil, err
			}
			rules[index-1] = rule
		case 3:
			if len(rules) == 0 {
				a.terminal.errorf(language, "没有可删除的规则。\n", "There are no rules to delete.\n")
				continue
			}
			index, err := a.terminal.choose(language, "规则序号", "Rule number", len(rules), 1)
			if err != nil {
				return nil, err
			}
			rules = append(rules[:index-1], rules[index:]...)
		default:
			if err := config.ValidateRestoreOverrides(sourceDirs, rules); err != nil {
				a.terminal.errorf(language, "%v\n", "%v\n", sanitizeError(err))
				continue
			}
			if len(rules) == 0 {
				return nil, nil
			}
			return rules, nil
		}
	}
}

func (a *App) promptRestoreOverride(
	language string,
	sourceDirs []string,
	current config.RestoreOverride,
	others []config.RestoreOverride,
) (config.RestoreOverride, error) {
	for {
		value, err := a.terminal.prompt(language,
			"特殊路径（绝对路径）", "Special path (absolute)", current.Path)
		if err != nil {
			return config.RestoreOverride{}, err
		}
		rule := config.RestoreOverride{
			Path: filepath.Clean(strings.TrimSpace(value)),
			Mode: current.Mode,
		}
		if rule.Mode == "" {
			rule.Mode = config.RestoreKeep
		}
		defaultChoice := 3
		switch rule.Mode {
		case config.RestoreReplace:
			defaultChoice = 1
		case config.RestoreMerge:
			defaultChoice = 2
		}
		a.terminal.printf(language,
			"路径恢复方式：1. 完整替换  2. 合并覆盖  3. 本地优先\n",
			"Path restore mode: 1. Replace  2. Merge  3. Keep local files\n")
		choice, err := a.terminal.choose(language, "路径恢复方式", "Path restore mode", 3, defaultChoice)
		if err != nil {
			return config.RestoreOverride{}, err
		}
		switch choice {
		case 1:
			rule.Mode = config.RestoreReplace
		case 2:
			rule.Mode = config.RestoreMerge
		default:
			rule.Mode = config.RestoreKeep
		}
		candidate := append([]config.RestoreOverride(nil), others...)
		candidate = append(candidate, rule)
		if err := config.ValidateRestoreOverrides(sourceDirs, candidate); err != nil {
			a.terminal.errorf(language, "%v\n", "%v\n", sanitizeError(err))
			continue
		}
		return rule, nil
	}
}

func restoreModeLabel(language, mode string) string {
	switch mode {
	case config.RestoreReplace:
		return message(language, "完整替换", "replace")
	case config.RestoreMerge:
		return message(language, "合并覆盖", "merge")
	default:
		return message(language, "本地优先", "keep")
	}
}

func validatePromptSourceDirs(language string, sourceDirs []string) error {
	seen := make(map[string]struct{}, len(sourceDirs))
	for _, sourceDir := range sourceDirs {
		if !filepath.IsAbs(sourceDir) || sourceDir == "/" {
			return fmt.Errorf(message(language,
				"源目录必须是绝对路径且不能是 /：%s", "source directory must be absolute and cannot be /: %s"), sourceDir)
		}
		clean := filepath.Clean(sourceDir)
		if _, ok := seen[clean]; ok {
			return errors.New(message(language,
				"源目录不能重复", "source directories must not be duplicated"))
		}
		for previous := range seen {
			if promptPathWithin(previous, clean) || promptPathWithin(clean, previous) {
				return errors.New(message(language,
					"源目录不能相同或互相嵌套", "source directories must not be equal or nested"))
			}
		}
		seen[clean] = struct{}{}
	}
	return nil
}

func promptPathWithin(parent, child string) bool {
	relative, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return relative == "." || (relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)))
}
