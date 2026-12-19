//go:build windows

package cli

import (
	"errors"
	"net/http"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/windows/svc"
)

const windowsServiceName = "StealthScale"

func runningAsWindowsService() bool {
	inService, err := svc.IsWindowsService()
	return err == nil && inService
}

type stealthScaleService struct {
	app interface{ Serve() error }
}

func (s *stealthScaleService) Execute(
	_ []string,
	req <-chan svc.ChangeRequest,
	status chan<- svc.Status,
) (bool, uint32) {
	const accepted = svc.AcceptStop | svc.AcceptShutdown
	status <- svc.Status{State: svc.StartPending}

	errCh := make(chan error, 1)
	go func() {
		errCh <- s.app.Serve()
	}()

	status <- svc.Status{State: svc.Running, Accepts: accepted}

	for {
		select {
		case err := <-errCh:
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				status <- svc.Status{State: svc.Stopped}
				return true, 1
			}
			status <- svc.Status{State: svc.Stopped}
			return false, 0
		case c := <-req:
			switch c.Cmd {
			case svc.Interrogate:
				status <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				status <- svc.Status{State: svc.StopPending}
				if p, err := os.FindProcess(os.Getpid()); err == nil {
					_ = p.Signal(os.Interrupt)
					_ = p.Signal(syscall.SIGTERM)
				}
				select {
				case <-errCh:
				case <-time.After(10 * time.Second):
				}
				status <- svc.Status{State: svc.Stopped}
				return false, 0
			}
		}
	}
}

func runServeAsWindowsService(app interface{ Serve() error }) error {
	return svc.Run(windowsServiceName, &stealthScaleService{app: app})
}
