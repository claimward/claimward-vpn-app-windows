// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime/debug"
	"time"

	"github.com/go-mswin/svc"
)

// This file is the helper's use of github.com/go-mswin/svc. It builds on any
// system, so that the install configuration, the handler and the install and
// uninstall steps are tested everywhere; service_windows.go wires them to the
// Service Control Manager.

const (
	// uninstallTimeout is how long uninstall waits for the service to stop.
	uninstallTimeout = 20 * time.Second
	// maxLogSize is the size past which helper.log is started afresh.
	maxLogSize = 10 << 20
	// serviceSDDL is the DACL Windows gives a new service (SYSTEM, the
	// Administrators, interactive and service logons may query it). svc
	// always sets a DACL, and its own default would take the query right from
	// ordinary users; this keeps what v0.8.5 and earlier left in place.
	serviceSDDL = "D:(A;;CCLCSWRPWPDTLOCRRC;;;SY)(A;;CCDCLCSWRPWPDTLOCRSDRCWDWO;;;BA)" +
		"(A;;CCLCSWLOCRRC;;;IU)(A;;CCLCSWLOCRRC;;;SU)"
)

// serviceConfig is what install registers: this executable, run with the
// configuration, as LocalSystem at boot, restarted after 5 s and then 30 s
// when it fails, the failure count reset after 24 h.
//
// Not set yet, and to be decided once the privileges wintun and WireGuard
// need have been measured on Windows: a restricted service SID, a required
// privileges list, a DACL of our own, a delayed automatic start.
func serviceConfig(exe, config string) svc.Config {
	return svc.Config{
		Name:        serviceName,
		DisplayName: displayName,
		Description: description,
		Exe:         exe,
		Args:        []string{"run", "-config", config},
		Account:     svc.AccountLocalSystem,
		StartType:   svc.StartAutomatic,
		Recovery: svc.Recovery{
			Actions: []svc.RecoveryAction{
				{Type: svc.ActionRestart, Delay: 5 * time.Second},
				{Type: svc.ActionRestart, Delay: 30 * time.Second},
				{Type: svc.ActionNone},
			},
			ResetPeriod: 24 * time.Hour,
		},
		SDDL: serviceSDDL,
	}
}

// manager is the svc package's management functions, replaceable by tests.
type manager struct {
	install   func(svc.Config) error
	uninstall func(name string, timeout time.Duration) error
	exe       func() (string, error) // the absolute path of this executable
	status    func(name string) (svc.ServiceStatus, error)
	sleep     func(time.Duration)
	out       io.Writer
}

// stopHint is what a person can do about a service that does not stop.
const stopHint = "end claimward-helper.exe in Task Manager (or restart Windows) and run uninstall again"

// pollInterval is how often uninstall looks at a service that is stopping.
const pollInterval = 300 * time.Millisecond

// waitStopping waits, up to uninstallTimeout, for a service that is already
// stopping (an earlier uninstall timed out, or somebody stopped it): asking
// it to stop again is refused by Windows while it is STOP_PENDING, so a retry
// would fail at once and never reach the delete.
func (m manager) waitStopping() error {
	if m.status == nil {
		return nil
	}
	for waited := time.Duration(0); ; waited += pollInterval {
		st, err := m.status(serviceName)
		if err != nil || st.State != svc.StopPending {
			return nil // uninstall reports what is wrong, or stops it itself
		}
		if waited >= uninstallTimeout {
			return fmt.Errorf("the service %s is still stopping after %s: %s: %w", serviceName, uninstallTimeout, stopHint, svc.ErrTimeout)
		}
		m.sleep(pollInterval)
	}
}

func (m manager) installService(config string) error {
	exe, err := m.exe()
	if err != nil {
		return err
	}
	if err := m.install(serviceConfig(exe, config)); err != nil {
		if errors.Is(err, svc.ErrExists) {
			return fmt.Errorf("the service %s already exists; uninstall it first: %w", serviceName, err)
		}
		return fmt.Errorf("install %s: %w", serviceName, err)
	}
	fmt.Fprintf(m.out, "installed %s (%s run -config %s); start it with: Start-Service %s\n", serviceName, exe, config, serviceName)
	return nil
}

func (m manager) uninstallService() error {
	if err := m.waitStopping(); err != nil {
		return err
	}
	if err := m.uninstall(serviceName, uninstallTimeout); err != nil {
		if errors.Is(err, svc.ErrNotInstalled) {
			return fmt.Errorf("the service %s is not installed: %w", serviceName, err)
		}
		if errors.Is(err, svc.ErrTimeout) {
			return fmt.Errorf("uninstall %s: the service did not stop in %s and was not removed; %s: %w", serviceName, uninstallTimeout, stopHint, err)
		}
		return fmt.Errorf("uninstall %s: %w", serviceName, err)
	}
	fmt.Fprintf(m.out, "removed %s\n", serviceName)
	return nil
}

// handler is the service body: the daemon, from the Service Control
// Manager's start to its stop.
func (d daemon) handler(config string) svc.Handler {
	return func(ctx context.Context, ready func()) error {
		// svc turns a panic into a clean "stopped, exit code 1", which the
		// Service Control Manager does not treat as a crash on a service
		// registered by v0.8.5 (it never had the non-crash recovery flag).
		// So the panic is logged, with its stack, and the process ends
		// without a stop report, as an unrecovered panic always did.
		defer func() {
			if r := recover(); r != nil {
				d.crash(r)
			}
		}()
		stop, err := d.start(config)
		if err != nil {
			return err
		}
		ready()
		<-ctx.Done()
		stop()
		return nil
	}
}

// crash logs a panic and its stack to helper.log and ends the process with
// exit code 2, the status of an unrecovered Go panic. The stack holds
// function names, file paths and argument words (pointers and integers), not
// the contents of strings, so it carries no token or key.
func (d daemon) crash(r any) {
	d.log.Error("panic in the service; ending the process so that the recovery actions apply",
		"panic", fmt.Sprint(r), "stack", string(debug.Stack()))
	if d.exit != nil {
		d.exit(2)
		return
	}
	os.Exit(2)
}

// runService runs the daemon under svc.Run, which is the Service Control
// Manager's cycle in a service and the foreground until Ctrl+C otherwise.
// After a requested stop the SCM is always told exit code 0, so what Run
// returns is logged here: nobody else sees it.
func runService(run func(string, svc.Handler) error, d daemon, config string, inService bool) error {
	err := run(serviceName, d.handler(config))
	if err != nil && inService {
		d.log.Error("service ended with an error", "err", err)
	}
	return err
}

// openLog is helper.log beside the configuration, under the directory's
// ACL (SYSTEM and Administrators), started afresh past 10 MB. From a
// console it is stderr.
func openLog(config string, inService bool) (*slog.Logger, func()) {
	if !inService {
		return slog.New(slog.NewTextHandler(os.Stderr, nil)), func() {}
	}
	p := filepath.Join(filepath.Dir(config), "helper.log")
	if fi, err := os.Stat(p); err == nil && fi.Size() > maxLogSize {
		_ = os.Rename(p, p+".1")
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return slog.New(slog.NewTextHandler(os.Stderr, nil)), func() {}
	}
	log := slog.New(slog.NewTextHandler(f, nil))
	slog.SetDefault(log) // pkg/helper logs the socket group's fallback through it
	return log, func() { f.Close() }
}
