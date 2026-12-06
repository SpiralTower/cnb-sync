package app

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/SpiralTower/cnb-sync/internal/backup"
	"github.com/SpiralTower/cnb-sync/internal/config"
	"github.com/SpiralTower/cnb-sync/internal/progress"
	"github.com/SpiralTower/cnb-sync/internal/remote"
	"github.com/SpiralTower/cnb-sync/internal/update"
)

type App struct {
	ConfigPath string
	Version    string
	In         io.Reader
	Out        io.Writer
	Err        io.Writer
	TTY        bool
	Now        func() time.Time
	Updater    update.Service

	terminal *terminal
}

func New(version string, in io.Reader, out, errOut io.Writer, tty bool) *App {
	return &App{
		ConfigPath: config.ConfigPath,
		Version:    version,
		In:         in,
		Out:        out,
		Err:        errOut,
		TTY:        tty,
		Now:        time.Now,
		Updater:    update.NewClient(),
	}
}

func (a *App) Run(args []string) int {
	opts, err := parseOptions(args)
	if err != nil {
		fmt.Fprintf(a.Err, "%s\n", err)
		fmt.Fprintln(a.Out, helpText("zh-CN"))
		return 2
	}
	a.terminal = newTerminal(a.In, a.Out, a.Err, a.TTY)

	switch opts.command {
	case commandHelp:
		language := config.LanguageChinese
		if cfg, err := config.Load(a.ConfigPath); err == nil {
			language = cfg.Language
		}
		fmt.Fprintln(a.Out, helpText(language))
		return 0
	case commandVersion:
		fmt.Fprintf(a.Out, "cnb-sync %s\n", a.Version)
		return 0
	case commandConfig:
		return a.runConfig(opts.configSection)
	case commandUpdate:
		return a.runUpdate()
	case commandMenu:
		if len(args) == 0 && a.TTY {
			if stop, code := a.checkForUpdateOnStartup(); stop {
				return code
			}
		}
		return a.runMenu()
	default:
		return a.runExplicit(opts)
	}
}

func (a *App) runExplicit(opts options) int {
	cfg, err := config.Load(a.ConfigPath)
	if err != nil {
		return a.configFailure("zh-CN", err)
	}
	profile, err := a.selectProfile(cfg, opts.profile)
	if err != nil {
		return a.commandFailure(cfg.Language, err)
	}

	switch opts.command {
	case commandUpload:
		return a.upload(cfg, profile, opts.yes)
	case commandResume:
		return a.resume(cfg, profile)
	case commandList:
		return a.list(cfg, profile)
	case commandDownload:
		return a.download(cfg, profile, opts.yes, opts.merge)
	default:
		return a.commandFailure(cfg.Language, errors.New("unsupported command"))
	}
}

func (a *App) runMenu() int {
	cfg, loadErr := config.Load(a.ConfigPath)
	if loadErr == nil {
		language, err := a.ensureLanguage(&cfg, true)
		if err != nil {
			return a.commandFailure(config.LanguageChinese, err)
		}
		follow, err := a.terminal.confirm(language,
			"是否遵循当前配置？", "Follow the current configuration?", true)
		if err != nil {
			return a.commandFailure(language, err)
		}
		if !follow {
			if code := a.initializeConfiguration(&cfg); code != 0 {
				return code
			}
		}
	} else {
		language := config.LanguageChinese
		defaults := config.Defaults()
		if config.IsMissing(loadErr) {
			chosen, err := a.ensureLanguage(&defaults, true)
			if err != nil {
				return a.commandFailure(language, err)
			}
			language = chosen
		}
		configure, err := a.terminal.confirm(language,
			"配置文件不可用，是否现在配置？", "The configuration is unavailable. Configure it now?", true)
		if err != nil {
			return a.commandFailure(language, err)
		}
		if !configure {
			return a.configFailure(language, loadErr)
		}
		defaults.Language = language
		if code := a.initializeConfiguration(&defaults); code != 0 {
			return code
		}
		cfg, loadErr = config.Load(a.ConfigPath)
	}
	if loadErr != nil {
		return a.configFailure(cfg.Language, loadErr)
	}
	language := cfg.Language

	for {
		a.terminal.printf(language,
			"\n1. 上传备份\n2. 列出归档\n3. 下载恢复\n4. 编辑备份项\n5. 更新配置\n6. 切换语言\n7. 继续未完成的分片上传\n8. 检查更新\n0. 退出\n",
			"\n1. Upload backup\n2. List archives\n3. Download and restore\n4. Edit profiles\n5. Update settings\n6. Switch language\n7. Resume an unfinished multipart upload\n8. Check for updates\n0. Exit\n")
		choice, err := a.terminal.chooseRange(language, "请选择操作", "Select an operation", 0, 8, 0)
		if err != nil {
			return a.commandFailure(language, err)
		}
		switch choice {
		case 1:
			profile, err := a.selectProfile(cfg, "")
			if err != nil {
				a.commandFailure(language, err)
				continue
			}
			a.upload(cfg, profile, false)
		case 2:
			profile, err := a.selectProfile(cfg, "")
			if err != nil {
				a.commandFailure(language, err)
				continue
			}
			a.list(cfg, profile)
		case 3:
			profile, err := a.selectProfile(cfg, "")
			if err != nil {
				a.commandFailure(language, err)
				continue
			}
			a.download(cfg, profile, false, false)
			reloaded, err := config.Load(a.ConfigPath)
			if err != nil {
				return a.configFailure(language, err)
			}
			cfg = reloaded
			cfg.Language = language
		case 4:
			if code := a.configureProfiles(&cfg); code != 0 {
				return code
			}
		case 5:
			if code := a.configureSettings(&cfg); code != 0 {
				return code
			}
		case 6:
			chosen, err := a.switchLanguage(&cfg)
			if err != nil {
				a.commandFailure(language, err)
				continue
			}
			language = chosen
		case 7:
			profile, err := a.selectProfile(cfg, "")
			if err != nil {
				a.commandFailure(language, err)
				continue
			}
			a.resume(cfg, profile)
		case 8:
			if stop, code := a.checkForUpdateInMenu(language); stop {
				return code
			}
		case 0:
			return 0
		}
	}
}

func (a *App) upload(cfg config.Config, profile config.Profile, yes bool) int {
	language := cfg.Language
	if err := config.ValidateUpload(cfg, profile); err != nil {
		return a.commandFailure(language, err)
	}
	client, err := remote.NewClient(cfg.WebDAV)
	if err != nil {
		return a.commandFailure(language, err)
	}
	client.ConfigureUpload(cfg.Upload)

	at := a.Now().UTC()
	name := backup.ArchiveName(profile.Name, at)
	exists, err := client.Exists(profile, name)
	if err != nil {
		return a.commandFailure(language, err)
	}
	overwrite := false
	if exists {
		if yes {
			return a.commandFailure(language, errors.New(message(language,
				"远端同名归档已存在，--yes 模式不会覆盖。",
				"the remote archive already exists and --yes does not overwrite it.")))
		}
		overwrite, err = a.terminal.confirm(language,
			"远端同名归档已存在，是否覆盖？", "The remote archive already exists. Overwrite it?", false)
		if err != nil {
			return a.commandFailure(language, err)
		}
		if !overwrite {
			a.terminal.printf(language, "已取消。\n", "Cancelled.\n")
			return 0
		}
	}

	if err := ensurePrivateDirectory(cfg.Storage.TempDir); err != nil {
		return a.commandFailure(language, err)
	}
	localPath := filepath.Join(cfg.Storage.TempDir, name)
	if _, err := os.Stat(localPath); err == nil {
		return a.commandFailure(language, fmt.Errorf(message(language,
			"本地归档已存在：%s", "local archive already exists: %s"), localPath))
	} else if !errors.Is(err, os.ErrNotExist) {
		return a.commandFailure(language, err)
	}

	a.terminal.printf(language, "正在创建加密归档 %s\n", "Creating encrypted archive %s\n", name)
	if err := backup.CreateEncryptedArchive(backup.ArchiveOptions{
		SourceDirs:  profile.SourceDirs,
		Profile:     profile.Name,
		Password:    profile.EncryptionPassword(cfg),
		Destination: localPath,
		OnWarning: func(path string) {
			fmt.Fprintf(a.Err, "警告：忽略 Unix 套接字 %s\nWarning: ignoring Unix socket %s\n", path, path)
		},
	}); err != nil {
		return a.commandFailure(language, err)
	}
	info, err := os.Stat(localPath)
	if err != nil {
		return a.commandFailure(language, err)
	}
	label := message(language, "上传", "Upload")
	reporter := progress.New(a.Out, info.Size(), label, a.TTY)
	var uploadErr error
	if profile.MultipartUpload {
		uploadErr = client.UploadMultipart(profile, name, localPath, overwrite, cfg.Upload, at, reporter)
	} else {
		uploadErr = client.Upload(profile, name, localPath, overwrite, reporter)
	}
	if uploadErr != nil {
		if !profile.MultipartUpload {
			_ = os.Remove(localPath)
		}
		return a.commandFailure(language, uploadErr)
	}
	reporter.Finish()
	a.terminal.printf(language, "上传完成：%s\n本地加密归档：%s\n", "Upload complete: %s\nLocal encrypted archive: %s\n", name, localPath)
	return 0
}

func (a *App) resume(cfg config.Config, profile config.Profile) int {
	language := cfg.Language
	if !profile.MultipartUpload {
		return a.commandFailure(language, errors.New(message(language,
			"该备份项未启用分片上传。", "multipart upload is not enabled for this profile.")))
	}
	if err := cfg.ValidateForRemote(); err != nil {
		return a.commandFailure(language, err)
	}
	if err := ensurePrivateDirectory(cfg.Storage.TempDir); err != nil {
		return a.commandFailure(language, err)
	}
	name, localPath, err := latestLocalArchive(cfg.Storage.TempDir, profile.Name, language)
	if err != nil {
		return a.commandFailure(language, err)
	}
	a.terminal.printf(language, "选中的本地归档：%s\n", "Selected local archive: %s\n", localPath)

	client, err := remote.NewClient(cfg.WebDAV)
	if err != nil {
		return a.commandFailure(language, err)
	}
	client.ConfigureUpload(cfg.Upload)
	completed, err := client.Exists(profile, name)
	if err != nil {
		return a.commandFailure(language, err)
	}
	if completed {
		a.terminal.printf(language, "分片上传已完成：%s\n", "Multipart upload is already complete: %s\n", name)
		return 0
	}

	info, err := os.Stat(localPath)
	if err != nil {
		return a.commandFailure(language, err)
	}
	label := message(language, "上传", "Upload")
	reporter := progress.New(a.Out, info.Size(), label, a.TTY)
	err = client.ResumeMultipart(profile, name, localPath, cfg.Upload, reporter)
	if errors.Is(err, remote.ErrArchiveComplete) {
		a.terminal.printf(language, "分片上传已完成：%s\n", "Multipart upload is already complete: %s\n", name)
		return 0
	}
	if err != nil {
		return a.commandFailure(language, err)
	}
	reporter.Finish()
	a.terminal.printf(language, "续传完成：%s\n本地加密归档：%s\n", "Resume complete: %s\nLocal encrypted archive: %s\n", name, localPath)
	return 0
}

func latestLocalArchive(directory, profile, language string) (string, string, error) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return "", "", fmt.Errorf("list local encrypted archives: %w", err)
	}
	var newestName string
	var newestTime time.Time
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		at, valid := backup.ParseArchiveName(profile, entry.Name())
		if !valid || (!newestTime.IsZero() && !at.After(newestTime)) {
			continue
		}
		newestName = entry.Name()
		newestTime = at
	}
	if newestName == "" {
		return "", "", fmt.Errorf(message(language,
			"备份项 %s 没有可续传的本地加密归档。", "profile %s has no local encrypted archive to resume"), profile)
	}
	return newestName, filepath.Join(directory, newestName), nil
}

func (a *App) list(cfg config.Config, profile config.Profile) int {
	language := cfg.Language
	if err := cfg.ValidateForRemote(); err != nil {
		return a.commandFailure(language, err)
	}
	client, err := remote.NewClient(cfg.WebDAV)
	if err != nil {
		return a.commandFailure(language, err)
	}
	client.ConfigureUpload(cfg.Upload)
	archives, err := client.List(profile)
	if err != nil {
		return a.commandFailure(language, err)
	}
	if len(archives) == 0 {
		a.terminal.printf(language, "%s\n", "%s\n", noArchives(language, profile.Name))
		return 0
	}
	headers := []string{
		message(language, "文件", "File"),
		categoryLabel(language),
		message(language, "归档时间（UTC）", "Archive time (UTC)"),
		message(language, "大小", "Size"),
	}
	rows := make([][]string, 0, len(archives))
	for _, archive := range archives {
		rows = append(rows, []string{
			archive.Name,
			archive.Category,
			archive.Time.UTC().Format("2006-01-02 15:04:05"),
			formatArchiveSize(archive.Size),
		})
	}
	alignments := []tableAlignment{tableAlignLeft, tableAlignLeft, tableAlignLeft, tableAlignRight}
	a.terminal.printf(language, "%s", "%s", renderTable(headers, rows, alignments))
	return 0
}

func (a *App) download(cfg config.Config, profile config.Profile, yes, merge bool) int {
	language := cfg.Language
	if err := config.ValidateDownload(cfg, profile); err != nil {
		return a.commandFailure(language, err)
	}
	mode, err := a.chooseRestoreMode(language, profile, merge, yes)
	if err != nil {
		return a.commandFailure(language, err)
	}
	if err := validateRestorePreflight(profile.SourceDirs, mode); err != nil {
		return a.commandFailure(language, err)
	}
	client, err := remote.NewClient(cfg.WebDAV)
	if err != nil {
		return a.commandFailure(language, err)
	}
	client.ConfigureUpload(cfg.Upload)
	archives, err := client.List(profile)
	if err != nil {
		return a.commandFailure(language, err)
	}
	if len(archives) == 0 {
		return a.commandFailure(language, errors.New(noArchives(language, profile.Name)))
	}

	selected := archives[0]
	if !yes {
		a.terminal.printf(language, "可用归档（按时间倒序）：\n", "Available archives (newest first):\n")
		for index, archive := range archives {
			a.terminal.printf("%d. %s  %s  %s\n", "%d. %s  %s  %s\n", "%d. %s  %s  %s\n",
				index+1, archive.Name, archive.Time.UTC().Format("2006-01-02 15:04:05"), formatArchiveSize(archive.Size))
		}
		index, err := a.terminal.choose(language, "选择归档（回车为最新）", "Select an archive (Enter for latest)", len(archives), 1)
		if err != nil {
			return a.commandFailure(language, err)
		}
		selected = archives[index-1]
	}

	if !yes {
		targets := strings.Join(profile.SourceDirs, ", ")
		chinese := fmt.Sprintf("将完整替换目录 %s，删除归档外文件。是否继续？", targets)
		english := fmt.Sprintf("The entire directories %s will be replaced and files outside the archive will be deleted. Continue?", targets)
		if mode == backup.RestoreMerge {
			chinese = fmt.Sprintf("将合并覆盖目录 %s，未涉及的归档外文件将保留，类型冲突路径将被整体替换。是否继续？", targets)
			english = fmt.Sprintf("The directories %s will be merged. Unrelated files outside the archive will be kept, and conflicting paths will be replaced entirely. Continue?", targets)
		}
		overwrite, err := a.terminal.confirm(language, chinese, english, false)
		if err != nil {
			return a.commandFailure(language, err)
		}
		if !overwrite {
			a.terminal.printf(language, "已取消。\n", "Cancelled.\n")
			return 0
		}
	}

	if err := ensurePrivateDirectory(cfg.Storage.TempDir); err != nil {
		return a.commandFailure(language, err)
	}
	workDir, err := os.MkdirTemp(cfg.Storage.TempDir, ".download-*")
	if err != nil {
		return a.commandFailure(language, err)
	}
	defer os.RemoveAll(workDir)
	encryptedPath := filepath.Join(workDir, selected.Name)

	label := message(language, "下载", "Download")
	reporter := progress.New(a.Out, selected.Size, label, a.TTY)
	a.terminal.printf(language, "正在下载 %s\n", "Downloading %s\n", selected.Name)
	if err := client.Download(profile, selected, encryptedPath, reporter); err != nil {
		return a.commandFailure(language, err)
	}
	reporter.Finish()
	targets := strings.Join(profile.SourceDirs, ", ")
	a.terminal.printf(language, "正在恢复至 %s\n", "Restoring to %s\n", targets)
	var events []backup.RestoreEvent
	err = backup.Restore(encryptedPath, profile.SourceDirs, profile.EncryptionPassword(cfg), backup.RestoreOptions{
		Mode: mode,
		OnItem: func(event backup.RestoreEvent) {
			events = append(events, event)
		},
	})
	if err != nil {
		return a.commandFailure(language, err)
	}
	if mode == backup.RestoreMerge {
		for _, event := range events {
			label := message(language, "新增", "new")
			switch event.Action {
			case backup.RestoreActionOverwrite:
				label = message(language, "覆盖", "overwrite")
			case backup.RestoreActionMerge:
				label = message(language, "合并", "merge")
			}
			a.terminal.printf(language, "%s %s %s\n", "%s %s %s\n", event.Target, label, event.Path)
		}
	}
	a.terminal.printf(language, "恢复完成：%s\n", "Restore complete: %s\n", targets)
	return 0
}

func (a *App) chooseRestoreMode(language string, profile config.Profile, merge, yes bool) (backup.RestoreMode, error) {
	if merge {
		return backup.RestoreMerge, nil
	}
	switch profile.RestoreMode {
	case config.RestoreReplace:
		return backup.RestoreReplace, nil
	case config.RestoreMerge:
		return backup.RestoreMerge, nil
	}
	if yes || !a.TTY {
		return backup.RestoreReplace, nil
	}

	defaultChoice := 1
	a.terminal.printf(language,
		"请选择恢复方式：\n1. 完整替换（删除归档外文件）\n2. 合并覆盖（保留未涉及条目，冲突路径整体替换）\n",
		"Select restore mode:\n1. Replace completely (delete files outside the archive)\n2. Merge (keep unrelated entries and replace conflicting paths entirely)\n")
	choice, err := a.terminal.choose(language, "恢复方式", "Restore mode", 2, defaultChoice)
	if err != nil {
		return "", err
	}
	mode := backup.RestoreReplace
	if choice == 2 {
		mode = backup.RestoreMerge
	}
	return mode, nil
}

func validateRestorePreflight(targetDirs []string, mode backup.RestoreMode) error {
	for _, targetDir := range targetDirs {
		inspection, err := backup.InspectRestoreTarget(targetDir)
		if err != nil {
			return fmt.Errorf("inspect restore target %s: %w", targetDir, err)
		}
		if err := inspection.Validate(mode); err != nil {
			return fmt.Errorf("restore target %s: %w", targetDir, err)
		}
	}
	return nil
}

func (a *App) selectProfile(cfg config.Config, requested string) (config.Profile, error) {
	language := cfg.Language
	if requested != "" {
		profile, ok := cfg.Profile(requested)
		if !ok {
			return config.Profile{}, fmt.Errorf(message(language,
				"未知备份项 %q", "unknown profile %q"), requested)
		}
		return profile, nil
	}
	if len(cfg.Profiles) == 0 {
		return config.Profile{}, errors.New(message(language,
			"配置中没有备份项", "the configuration has no profiles"))
	}
	if !a.TTY {
		return config.Profile{}, errors.New(message(language,
			"非交互环境必须指定备份项", "a profile argument is required in a non-interactive environment"))
	}
	a.terminal.printf(language, "请选择备份项：\n", "Select a profile:\n")
	for index, profile := range cfg.Profiles {
		a.terminal.printf("%d. %s  (%s)\n", "%d. %s  (%s)\n", "%d. %s  (%s)\n",
			index+1, profile.Name, strings.Join(profile.SourceDirs, ", "))
	}
	index, err := a.terminal.choose(language, "备份项", "Profile", len(cfg.Profiles), 1)
	if err != nil {
		return config.Profile{}, err
	}
	return cfg.Profiles[index-1], nil
}

func (a *App) configFailure(language string, err error) int {
	a.terminal.errorf(language, "错误：%v\n", "Error: %v\n", sanitizeError(err))
	a.terminal.errorf("%s\n", "%s\n", configHint(language))
	return 1
}

func (a *App) commandFailure(language string, err error) int {
	a.terminal.errorf(language, "错误：%v\n", "Error: %v\n", sanitizeError(err))
	return 1
}

func ensurePrivateDirectory(directory string) error {
	info, err := os.Lstat(directory)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return errors.New("private working directory must not be a symbolic link")
		}
		if !info.IsDir() {
			return errors.New("private working directory is not a directory")
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect private working directory: %w", err)
	}

	if err := os.MkdirAll(filepath.Dir(directory), 0o700); err != nil {
		return fmt.Errorf("create private working directory parent: %w", err)
	}
	if err := os.Mkdir(directory, 0o700); err != nil {
		return fmt.Errorf("create private working directory: %w", err)
	}
	if err := os.Chmod(directory, 0o700); err != nil {
		return fmt.Errorf("secure private working directory: %w", err)
	}
	return nil
}

func sanitizeError(err error) string {
	text := err.Error()
	for _, marker := range []string{"password=", "password:", "secret=", "secret:"} {
		if index := strings.Index(strings.ToLower(text), marker); index >= 0 {
			text = text[:index] + marker + " [redacted]"
		}
	}
	return text
}
