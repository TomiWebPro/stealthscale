// Copyright (c) 2026 TomiWebPro <TomiWebPro@gmail.com>
// SPDX-License-Identifier: BSD-3-Clause

package cli

import (
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"

	"github.com/pterm/pterm"
)

const maxSecretInputBytes = 16 << 10

// readSecretInput loads a secret value in priority order:
//  1. Explicit CLI flag (emits a multi-user exposure warning to stderr)
//  2. File path or "-" for stdin (enforces 0600-style permissions on POSIX)
//  3. Environment variable
//
// Temporary byte buffers are zeroized before returning.
func readSecretInput(flagVal, filePath, envVar, label string) (string, error) {
	if flagVal != "" {
		pterm.Warning.Printf("%s passed on command line is visible to other users via process listing; prefer %s or %s-file\n", label, envVar, label)
		return strings.TrimSpace(flagVal), nil
	}
	if filePath != "" {
		var raw []byte
		var err error
		if filePath == "-" {
			raw, err = io.ReadAll(io.LimitReader(os.Stdin, maxSecretInputBytes+1))
			if err != nil {
				return "", fmt.Errorf("reading %s from stdin: %w", label, err)
			}
			if len(raw) > maxSecretInputBytes {
				clear(raw)
				return "", fmt.Errorf("%s input from stdin exceeds %d bytes", label, maxSecretInputBytes)
			}
		} else {
			if runtime.GOOS != "windows" {
				if fi, statErr := os.Stat(filePath); statErr == nil && fi.Mode().Perm()&0o077 != 0 {
					return "", fmt.Errorf("refusing to read %s from %q with insecure permissions %04o (run chmod 600)", label, filePath, fi.Mode().Perm())
				}
			}
			raw, err = os.ReadFile(filePath)
			if err != nil {
				return "", fmt.Errorf("reading %s-file %q: %w", label, filePath, err)
			}
		}
		val := strings.TrimSpace(string(raw))
		clear(raw)
		return val, nil
	}
	if envVar != "" {
		return strings.TrimSpace(os.Getenv(envVar)), nil
	}
	return "", nil
}
