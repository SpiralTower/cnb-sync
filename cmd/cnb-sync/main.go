package main

import (
	"os"

	"github.com/SpiralTower/cnb-sync/internal/app"
	"golang.org/x/term"
)

var version = "dev"
var configPath string

func main() {
	interactive := isTerminal(os.Stdin)
	application := app.New(version, os.Stdin, os.Stdout, os.Stderr, interactive)
	if configPath != "" {
		application.ConfigPath = configPath
	}
	os.Exit(application.Run(os.Args[1:]))
}

func isTerminal(file *os.File) bool {
	return term.IsTerminal(int(file.Fd()))
}
