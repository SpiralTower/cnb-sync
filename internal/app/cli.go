package app

import (
	"errors"
	"fmt"
	"strings"
)

const (
	commandMenu     = "menu"
	commandUpload   = "upload"
	commandResume   = "resume"
	commandList     = "list"
	commandDownload = "download"
	commandConfig   = "config"
	commandUpdate   = "update"
	commandHelp     = "help"
	commandVersion  = "version"

	configSectionProfiles = "profiles"
	configSectionSettings = "settings"
)

type options struct {
	command       string
	configSection string
	profile       string
	yes           bool
	merge         bool
}

func parseOptions(args []string) (options, error) {
	result := options{command: commandMenu}
	commandSeen := false
	for _, arg := range args {
		switch {
		case arg == "--yes":
			result.yes = true
		case arg == "--merge":
			result.merge = true
		case arg == "--help" || arg == "-h":
			if err := setCommand(&result, &commandSeen, commandHelp); err != nil {
				return options{}, err
			}
		case arg == "--version" || arg == "-v":
			if err := setCommand(&result, &commandSeen, commandVersion); err != nil {
				return options{}, err
			}
		case arg == "--update":
			if err := setCommand(&result, &commandSeen, commandUpdate); err != nil {
				return options{}, err
			}
		case arg == "--config":
			return options{}, errors.New("--config requires a section: use --config=profiles or --config=settings")
		case strings.HasPrefix(arg, "--config="):
			section, _ := strings.CutPrefix(arg, "--config=")
			if section != configSectionProfiles && section != configSectionSettings {
				return options{}, fmt.Errorf("unknown --config section %q: use --config=profiles or --config=settings", section)
			}
			if err := setCommand(&result, &commandSeen, commandConfig); err != nil {
				return options{}, err
			}
			result.configSection = section
		case arg == "--upload" || strings.HasPrefix(arg, "--upload="):
			if err := setCommand(&result, &commandSeen, commandUpload); err != nil {
				return options{}, err
			}
			if value, ok := strings.CutPrefix(arg, "--upload="); ok {
				if err := setProfile(&result, value); err != nil {
					return options{}, err
				}
			}
		case arg == "--resume" || strings.HasPrefix(arg, "--resume="):
			if err := setCommand(&result, &commandSeen, commandResume); err != nil {
				return options{}, err
			}
			if value, ok := strings.CutPrefix(arg, "--resume="); ok {
				if err := setProfile(&result, value); err != nil {
					return options{}, err
				}
			}
		case arg == "--list" || strings.HasPrefix(arg, "--list="):
			if err := setCommand(&result, &commandSeen, commandList); err != nil {
				return options{}, err
			}
			if value, ok := strings.CutPrefix(arg, "--list="); ok {
				if err := setProfile(&result, value); err != nil {
					return options{}, err
				}
			}
		case arg == "--download" || strings.HasPrefix(arg, "--download="):
			if err := setCommand(&result, &commandSeen, commandDownload); err != nil {
				return options{}, err
			}
			if value, ok := strings.CutPrefix(arg, "--download="); ok {
				if err := setProfile(&result, value); err != nil {
					return options{}, err
				}
			}
		case strings.HasPrefix(arg, "-"):
			return options{}, fmt.Errorf("unknown option %q", arg)
		default:
			if result.command != commandUpload && result.command != commandResume &&
				result.command != commandList && result.command != commandDownload {
				return options{}, fmt.Errorf("unexpected argument %q", arg)
			}
			if err := setProfile(&result, arg); err != nil {
				return options{}, err
			}
		}
	}
	if result.command == commandMenu && result.yes {
		return options{}, errors.New("--yes requires a command")
	}
	if result.merge && result.command != commandDownload {
		return options{}, errors.New("--merge may only be used with --download")
	}
	return result, nil
}

func setCommand(options *options, seen *bool, command string) error {
	if *seen {
		return errors.New("only one command may be specified")
	}
	*seen = true
	options.command = command
	return nil
}

func setProfile(options *options, profile string) error {
	if profile == "" {
		return errors.New("profile name must not be empty")
	}
	if options.profile != "" {
		return errors.New("only one profile may be specified")
	}
	options.profile = profile
	return nil
}
