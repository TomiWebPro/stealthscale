// Copyright (c) 2026 TomiWebPro <TomiWebPro@gmail.com>
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/jagottsicher/termcolor"
	"github.com/tomiwebpro/stealthscale/cmd/stealthscale/cli"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

func main() {
	colors := termcolor.SupportLevel(os.Stderr) != termcolor.LevelNone

	// Adhere to no-color.org manifesto of allowing users to
	// turn off color in cli/services
	if _, noColorIsSet := os.LookupEnv("NO_COLOR"); noColorIsSet {
		colors = false
	}

	zerolog.TimeFieldFormat = zerolog.TimeFormatUnix
	log.Logger = log.Output(zerolog.ConsoleWriter{
		Out:        os.Stderr,
		TimeFormat: time.RFC3339,
		NoColor:    !colors,
	})

	// When built/packaged as the Windows tray controller binary (GUI subsystem),
	// default to the tray controller if no subcommand was provided.
	if runtime.GOOS == "windows" && len(os.Args) == 1 {
		base := strings.ToLower(strings.TrimSuffix(filepath.Base(os.Args[0]), filepath.Ext(os.Args[0])))
		if base == "stscale-tray" || base == "stealthscaletray" || base == "stealthscale-tray" {
			os.Args = append(os.Args, "tray")
		}
	}

	cli.Execute()
}