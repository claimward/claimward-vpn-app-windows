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
			// CrashOnly stays false: a stop with a non-zero exit code, as a
			// handler error (a configuration that cannot be loaded) gives,
			// is a failure the actions apply to, not only a process that
			// dies. v0.8.5 registered the service without that flag;
			// install.ps1 sets it when it upgrades such a service.
		},
		SDDL: serviceSDDL,
	}
}

// manager is the svc package's management functions, replaceable by tests.
type manager struct {
	install   func(svc.Config) error
	uninstall func(name string, timeout time.Duration) error
	exe       func() (string, error) // the absolute path of this executable
	out       io.Writer
}

// stopHint is what a person can do about a service that does not stop.
const stopHint = "end claimward-helper.exe in Task Manager (or restart Windows) and run uninstall again"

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
	// svc waits for a service that is stopping (an earlier uninstall timed
	// out, or somebody stopped it) and gives ErrTimeout if it never stops.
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

// defaultCrashStopWait bounds how long a crash waits for the tunnel to come
// down before the process ends anyway.
const defaultCrashStopWait = 10 * time.Second

// handler is the service body: the daemon, from the Service Control
// Manager's start to its stop.
func (d daemon) handler(config string) svc.Handler {
	return func(ctx context.Context, ready func()) (err error) {
		// svc turns a panic into "stopped, exit code 1". A panic with no stop
		// requested is a crash of ours: it is logged, the tunnel is taken
		// down, and the process ends with exit code 2 without a stop report,
		// which the Service Control Manager restarts whatever the recovery
		// flag. A panic while stopping on request is only logged: the
		// operator asked for the service to be down, and the SCM is told so.
		var stop func()
		stopping := false
		defer func() {
			r := recover()
			if r == nil {
				return
			}
			if stopping {
				d.logPanic("panic while stopping the service", r)
				err = fmt.Errorf("panic while stopping the service: %T", r)
				return
			}
			d.crash(r, stop)
		}()
		var failed <-chan error
		stop, failed, err = d.start(config)
		if err != nil {
			return err
		}
		ready()
		select {
		case <-ctx.Done():
		case serveErr := <-failed:
			// Serving ended on its own: stop, and end with an error so that
			// the Service Control Manager sees a failure (and applies the
			// recovery actions) instead of a service that only looks running.
			stopping = true
			stop()
			return fmt.Errorf("the helper stopped serving: %w", serveErr)
		}
		stopping = true
		stop()
		return nil
	}
}

// logPanic logs a recovered panic to helper.log: the type of its value and
// the stack, never the value, which may hold what the failing code held (a
// token in an error text). The stack holds function names, file paths and
// argument words (pointers and integers), not the contents of strings. Call
// it from the deferred function that recovered, where the stack is the
// panicking goroutine's.
func (d daemon) logPanic(msg string, r any) {
	d.log.Error(msg, "panic_type", fmt.Sprintf("%T", r), "stack", string(debug.Stack()))
}

// crash logs a panic, takes the tunnel down with stop (nil when there is
// nothing to stop; bounded by d.stopWait, whatever stop does) and ends the
// process with exit code 2, the status of an unrecovered Go panic.
func (d daemon) crash(r any, stop func()) {
	d.logPanic("panic in the service; ending the process so that the recovery actions apply", r)
	if stop != nil {
		d.stopBounded(stop)
	}
	if d.exit != nil {
		d.exit(2)
		return
	}
	os.Exit(2)
}

// stopBounded runs stop in its own goroutine and waits for it, up to
// d.stopWait: the process is going to end, and a stop that hangs or panics
// must not keep it alive.
func (d daemon) stopBounded(stop func()) {
	wait := d.stopWait
	if wait <= 0 {
		wait = defaultCrashStopWait
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if r := recover(); r != nil {
				d.logPanic("panic while stopping after a panic", r)
			}
		}()
		stop()
	}()
	select {
	case <-done:
	case <-time.After(wait):
		d.log.Error("the tunnel did not come down in time; ending the process anyway", "wait", wait)
	}
}

// runService runs the daemon under svc.Run, which is the Service Control
// Manager's cycle in a service and the foreground until Ctrl+C otherwise.
// After a requested stop the SCM is always told exit code 0, so what Run
// returns is logged here: nobody else sees it. A panic outside the handler
// is a crash too.
func runService(run func(string, svc.Handler) error, d daemon, config string, inService bool) (err error) {
	defer func() {
		if r := recover(); r != nil {
			d.crash(r, nil)
		}
	}()
	err = run(serviceName, d.handler(config))
	if err != nil && inService {
		d.log.Error("service ended with an error", "err", err)
	}
	return err
}

// logPathTrusted is true when p does not exist, or is a regular file (no link,
// no reparse point) owned by SYSTEM or the Administrators. The service runs
// with high privileges: it writes only to a file it can vouch for.
func logPathTrusted(p string) bool {
	fi, err := os.Lstat(p)
	if err != nil {
		return os.IsNotExist(err)
	}
	if !fi.Mode().IsRegular() {
		return false
	}
	ok, err := ownerCheck(p)
	return err == nil && ok
}

// ownerCheck is replaceable by tests: whose files a test creates depends on
// the account that runs it.
var ownerCheck = ownedByTrusted

// openLog is helper.log beside the configuration, under the directory's
// ACL (SYSTEM and Administrators), started afresh past 10 MB. From a
// console it is stderr.
func openLog(config string, inService bool) (*slog.Logger, func()) {
	if !inService {
		return slog.New(slog.NewTextHandler(os.Stderr, nil)), func() {}
	}
	p := filepath.Join(filepath.Dir(config), "helper.log")
	if !logPathTrusted(p) {
		return slog.New(slog.NewTextHandler(os.Stderr, nil)), func() {}
	}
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
