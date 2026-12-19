//go:build !windows

package cli

import "errors"

var errNotWindowsService = errors.New("not running as a Windows service")

func runningAsWindowsService() bool {
	return false
}

func runServeAsWindowsService(_ interface{ Serve() error }) error {
	return errNotWindowsService
}
