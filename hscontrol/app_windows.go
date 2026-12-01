//go:build windows

package hscontrol

import (
	"context"
	"net"
	"os"
	"os/signal"
	"syscall"

	"github.com/Microsoft/go-winio"
	"github.com/tomiwebpro/stealthscale/hscontrol/util"
)

// ensureUnixSocketIsAbsent is a no-op on Windows — named pipes do not leave
// filesystem entries.
func (h *StealthScale) ensureUnixSocketIsAbsent() error {
	return nil
}

// localPipeSDDL is the security descriptor for the local control pipe.
//
// The service runs as LocalSystem, but the CLI and the tray controller run
// as the logged-in user in their own session. With a nil descriptor the
// pipe gets a default ACL that only SYSTEM/Administrators can open, so the
// tray shows "service unavailable" and the CLI times out for normal users.
// Grant SYSTEM and Administrators full access and Authenticated Users
// read/write (a duplex pipe needs both directions). Access to the pipe
// implies local trust — the HTTP API served on it skips auth deliberately.
const localPipeSDDL = "D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;GRGW;;;AU)"

// listenSocket creates the local control socket listener on Windows.
// It uses a Windows named pipe via go-winio. The socket path is expected to
// be a pipe path such as \\.\pipe\stealthscale or the URI form
// npipe:////./pipe/stealthscale.
func (h *StealthScale) listenSocket(_ context.Context) (net.Listener, error) {
	pipePath := h.cfg.UnixSocket
	if pipePath == "" {
		pipePath = `\\.\pipe\stealthscale`
	} else {
		pipePath = util.NormalizePipePath(pipePath)
		// If the config still contains a Unix-style path (e.g. from a Linux
		// config file copied to Windows), fall back to the default pipe.
		if !util.IsNamedPipe(pipePath) {
			pipePath = `\\.\pipe\stealthscale`
		}
	}
	return winio.ListenPipe(pipePath, &winio.PipeConfig{
		SecurityDescriptor: localPipeSDDL,
	})
}

// setupSignalNotify registers the signals relevant on Windows.
// SIGHUP does not exist on Windows; only SIGINT and SIGTERM are used for shutdown.
func setupSignalNotify(c chan os.Signal) {
	signal.Notify(c, syscall.SIGINT, syscall.SIGTERM)
}

// isSIGHUP always returns false on Windows — there is no SIGHUP policy reload.
func isSIGHUP(_ os.Signal) bool {
	return false
}
