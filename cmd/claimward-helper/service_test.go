// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/claimward/claimward-vpn-client/pkg/helper"
	"github.com/claimward/claimward-vpn-client/pkg/helperclient"
	"github.com/go-mswin/svc"
)

const testExe = `C:\Program Files\Claimward\claimward-helper.exe`

// The configuration install gives svc is the one v0.8.5 registered, and svc
// accepts it.
func TestServiceConfigKeepsTheRegistration(t *testing.T) {
	c := serviceConfig(testExe, defaultConfig)
	if c.Name != "ClaimwardHelper" || c.Account != svc.AccountLocalSystem || c.StartType != svc.StartAutomatic {
		t.Errorf("name, account or start type changed: %+v", c)
	}
	if want := []string{"run", "-config", defaultConfig}; !reflect.DeepEqual(c.Args, want) {
		t.Errorf("args %q, want %q", c.Args, want)
	}
	want := []svc.RecoveryAction{
		{Type: svc.ActionRestart, Delay: 5 * time.Second},
		{Type: svc.ActionRestart, Delay: 30 * time.Second},
		{Type: svc.ActionNone},
	}
	if !reflect.DeepEqual(c.Recovery.Actions, want) || c.Recovery.ResetPeriod != 24*time.Hour || c.Recovery.Disabled {
		t.Errorf("recovery %+v", c.Recovery)
	}
	// Not enabled until the privileges wintun and WireGuard need are measured.
	if c.RestrictedSID || len(c.RequiredPrivileges) != 0 || c.DelayedAutoStart {
		t.Errorf("a hardening option is on: %+v", c)
	}
	for name, err := range map[string]error{
		"name": svc.ValidateName(c.Name), "exe": svc.ValidateExe(c.Exe),
		"args": svc.ValidateArgs(c.Args), "sddl": svc.ValidateSDDL(c.SDDL),
	} {
		if err != nil {
			t.Errorf("svc refuses the %s: %v", name, err)
		}
	}
	if c.DisplayName != displayName || c.Description != description || displayName == "" || description == "" {
		t.Errorf("display name %q or description %q changed", c.DisplayName, c.Description)
	}
	if !strings.Contains(c.SDDL, ";;;IU)") {
		t.Errorf("the DACL no longer lets interactive users query the service: %s", c.SDDL)
	}
}

func TestInstallService(t *testing.T) {
	var got svc.Config
	var out bytes.Buffer
	m := manager{
		install: func(c svc.Config) error { got = c; return nil },
		exe:     func() (string, error) { return testExe, nil },
		out:     &out,
	}
	if err := m.installService(`D:\c\helper.json`); err != nil {
		t.Fatal(err)
	}
	if got.Exe != testExe || got.Args[2] != `D:\c\helper.json` {
		t.Errorf("installed %+v", got)
	}
	if !strings.Contains(out.String(), "Start-Service ClaimwardHelper") {
		t.Errorf("no hint to start it: %q", out.String())
	}

	m.install = func(svc.Config) error { return svc.ErrExists }
	err := m.installService("x")
	if !errors.Is(err, svc.ErrExists) || !strings.Contains(err.Error(), "uninstall it first") {
		t.Errorf("an existing service: %v", err)
	}
	m.install = func(svc.Config) error { return svc.ErrAccessDenied }
	if err := m.installService("x"); !errors.Is(err, svc.ErrAccessDenied) {
		t.Errorf("access denied: %v", err)
	}
	called := false
	m.install = func(svc.Config) error { called = true; return nil }
	m.exe = func() (string, error) { return "", errors.New("no exe") }
	if err := m.installService("x"); err == nil || called {
		t.Errorf("installed without an executable: %v, called %v", err, called)
	}
}

func running(string) (svc.ServiceStatus, error) { return svc.ServiceStatus{State: svc.Running}, nil }

func TestUninstallService(t *testing.T) {
	var name string
	var timeout time.Duration
	var out bytes.Buffer
	m := manager{uninstall: func(n string, d time.Duration) error { name, timeout = n, d; return nil }, status: running, out: &out}
	if err := m.uninstallService(); err != nil {
		t.Fatal(err)
	}
	if name != "ClaimwardHelper" || timeout != 20*time.Second {
		t.Errorf("uninstalled %q waiting %v", name, timeout)
	}
	if !strings.Contains(out.String(), "removed ClaimwardHelper") {
		t.Errorf("output %q", out.String())
	}
	m.uninstall = func(string, time.Duration) error { return svc.ErrNotInstalled }
	if err := m.uninstallService(); !errors.Is(err, svc.ErrNotInstalled) || !strings.HasPrefix(err.Error(), "the service ClaimwardHelper is not installed") {
		t.Errorf("not installed: %v", err)
	}
	m.uninstall = func(string, time.Duration) error { return svc.ErrTimeout }
	if err := m.uninstallService(); !errors.Is(err, svc.ErrTimeout) || !strings.HasPrefix(err.Error(), "uninstall ClaimwardHelper: ") {
		t.Errorf("timeout: %v", err)
	}
}

// A service that is still stopping (an earlier uninstall timed out) is waited
// for before uninstall asks again, and never reported removed while it is not.
func TestUninstallWaitsForAStoppingService(t *testing.T) {
	states := []svc.State{svc.StopPending, svc.StopPending, svc.Stopped}
	polls, slept, uninstalled := 0, 0, 0
	m := manager{
		status: func(string) (svc.ServiceStatus, error) {
			s := states[min(polls, len(states)-1)]
			polls++
			return svc.ServiceStatus{State: s}, nil
		},
		sleep: func(d time.Duration) {
			slept++
			if d != pollInterval {
				t.Errorf("slept %v", d)
			}
		},
		uninstall: func(string, time.Duration) error { uninstalled++; return nil },
		out:       io.Discard,
	}
	if err := m.uninstallService(); err != nil {
		t.Fatal(err)
	}
	if polls != 3 || slept != 2 || uninstalled != 1 {
		t.Errorf("polls %d, sleeps %d, uninstalls %d", polls, slept, uninstalled)
	}

	// A service that stays STOP_PENDING is an error that names the way out.
	slept, uninstalled = 0, 0
	m.status = func(string) (svc.ServiceStatus, error) { return svc.ServiceStatus{State: svc.StopPending}, nil }
	err := m.uninstallService()
	if !errors.Is(err, svc.ErrTimeout) || !strings.Contains(err.Error(), "Task Manager") || uninstalled != 0 {
		t.Errorf("stuck service: %v (uninstalls %d)", err, uninstalled)
	}
	if want := int(uninstallTimeout / pollInterval); slept != want {
		t.Errorf("slept %d times, want %d", slept, want)
	}

	// A running service, or a status that cannot be read, goes straight to uninstall.
	for _, st := range []func(string) (svc.ServiceStatus, error){
		func(string) (svc.ServiceStatus, error) { return svc.ServiceStatus{State: svc.Running}, nil },
		func(string) (svc.ServiceStatus, error) { return svc.ServiceStatus{}, errors.New("denied") },
	} {
		slept, uninstalled = 0, 0
		m.status = st
		if err := m.uninstallService(); err != nil || slept != 0 || uninstalled != 1 {
			t.Errorf("err %v, sleeps %d, uninstalls %d", err, slept, uninstalled)
		}
	}
}

// Without a status function there is nothing to wait for: uninstall goes
// straight ahead, and nothing panics.
func TestUninstallWithoutStatusDoesNotWait(t *testing.T) {
	uninstalled := 0
	m := manager{uninstall: func(string, time.Duration) error { uninstalled++; return nil }, out: io.Discard}
	var err error
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("waitStopping used a missing status function: %v", r)
			}
		}()
		err = m.uninstallService()
	}()
	if err != nil || uninstalled != 1 {
		t.Errorf("err %v, uninstalls %d", err, uninstalled)
	}
}

// A stop timeout inside uninstall says the service is still there.
func TestUninstallTimeoutNamesTheWayOut(t *testing.T) {
	m := manager{uninstall: func(string, time.Duration) error { return svc.ErrTimeout }, status: running, out: io.Discard}
	err := m.uninstallService()
	if !errors.Is(err, svc.ErrTimeout) || !strings.Contains(err.Error(), "was not removed") || !strings.Contains(err.Error(), "Task Manager") {
		t.Errorf("timeout: %v", err)
	}
}

// A panic anywhere in the handler, the start included, is logged with its
// stack and ends the process with exit code 2 instead of a clean stop.
func TestHandlerPanicEndsTheProcess(t *testing.T) {
	for name, d := range map[string]daemon{
		"in start": {load: func(string) (*helper.Config, error) { panic("boom in load") }},
	} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			code := -1
			d.log = slog.New(slog.NewTextHandler(&buf, nil))
			d.exit = func(c int) { code = c }
			err := d.handler("x")(context.Background(), func() { t.Error("ready after a panic") })
			if err != nil {
				t.Errorf("returned %v", err)
			}
			if code != 2 {
				t.Errorf("exit code %d, want 2", code)
			}
			if out := buf.String(); !strings.Contains(out, "boom in load") || !strings.Contains(out, "stack=") || !strings.Contains(out, "service_test.go") {
				t.Errorf("log lacks the panic or its stack: %q", out)
			}
		})
	}
}

// A panic after the daemon is running (here in ready) is handled the same way,
// and the daemon is not left listening.
func TestHandlerPanicAfterStart(t *testing.T) {
	dir, err := os.MkdirTemp("", "cwd")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "h.sock")
	var buf bytes.Buffer
	d := testDaemon(t, sock, slog.New(slog.NewTextHandler(&buf, nil)))
	code := -1
	d.exit = func(c int) { code = c }
	_ = d.handler("x")(context.Background(), func() { panic("boom in ready") })
	if code != 2 || !strings.Contains(buf.String(), "boom in ready") {
		t.Errorf("exit %d, log %q", code, buf.String())
	}
}

func testDaemon(t *testing.T, sock string, log *slog.Logger) daemon {
	return daemon{
		load: func(string) (*helper.Config, error) {
			return &helper.Config{Servers: []string{"https://vpn.example.org"}, Socket: sock}, nil
		},
		listen: func(s, _ string) (net.Listener, error) { return net.Listen("unix", s) },
		log:    log,
	}
}

// The handler starts the daemon, reports running, and a stop takes it down
// before the handler returns.
func TestHandlerStartsAndStops(t *testing.T) {
	dir, err := os.MkdirTemp("", "cwd")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "h.sock")
	d := testDaemon(t, sock, slog.New(slog.NewTextHandler(io.Discard, nil)))

	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- d.handler("helper.json")(ctx, func() { close(ready) }) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("returned before ready: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("never ready")
	}
	c := helperclient.New(sock)
	if resp, err := c.Status(); err != nil || !resp.OK {
		t.Fatalf("status %+v %v", resp, err)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("a requested stop returned %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("did not stop")
	}
	if c.Available() {
		t.Error("the socket still answers after the stop")
	}
}

// A daemon that cannot start is an error and never reports running.
func TestHandlerFailure(t *testing.T) {
	d := daemon{
		load: func(string) (*helper.Config, error) { return nil, errors.New("helper.json: owned by a user") },
		log:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ready := false
	var err error
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("handler went on after a failed start and panicked: %v", r)
			}
		}()
		err = d.handler("x")(ctx, func() { ready = true })
	}()
	if ready {
		t.Error("ready after a failed start")
	}
	if err == nil || !strings.Contains(err.Error(), "owned by a user") {
		t.Errorf("handler returned %v", err)
	}
}

// What Run returns is logged in a service (the SCM gets exit code 0 after a
// requested stop), and passed on.
func TestRunServiceLogsWhatRunReturns(t *testing.T) {
	var buf bytes.Buffer
	d := daemon{log: slog.New(slog.NewTextHandler(&buf, nil))}
	boom := errors.New("boom")
	var gotName string
	run := func(n string, h svc.Handler) error {
		gotName = n
		if h == nil {
			t.Error("no handler")
		}
		return boom
	}
	if err := runService(run, d, "x", true); !errors.Is(err, boom) {
		t.Errorf("returned %v", err)
	}
	if gotName != "ClaimwardHelper" || !strings.Contains(buf.String(), "boom") {
		t.Errorf("name %q, log %q", gotName, buf.String())
	}
	buf.Reset()
	if err := runService(func(string, svc.Handler) error { return nil }, d, "x", true); err != nil || buf.Len() != 0 {
		t.Errorf("a clean stop: %v, log %q", err, buf.String())
	}
	// From a console the error goes to the caller, who prints it: not twice.
	if err := runService(run, d, "x", false); !errors.Is(err, boom) || buf.Len() != 0 {
		t.Errorf("console: %v, log %q", err, buf.String())
	}
}

// The real svc.Run in console mode, off Windows, runs the handler in the
// foreground and refuses nothing: a handler that fails returns its error.
func TestRunConsoleReturnsTheHandlersError(t *testing.T) {
	d := daemon{
		load: func(string) (*helper.Config, error) { return nil, errors.New("no config") },
		log:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	// Bounded, so a handler that went on waiting for Ctrl+C is a failure
	// and not a hang.
	got := make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				got <- fmt.Errorf("panic: %v", r)
			}
		}()
		got <- runService(svc.Run, d, "x", false)
	}()
	select {
	case err := <-got:
		if err == nil || !strings.Contains(err.Error(), "no config") {
			t.Errorf("returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the console run went on after a failed start")
	}
}

func TestOpenLogRotatesPast10MB(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "helper.json")
	p := filepath.Join(dir, "helper.log")
	if err := os.WriteFile(p, bytes.Repeat([]byte("x"), maxLogSize+1), 0o600); err != nil {
		t.Fatal(err)
	}
	log, closeLog := openLog(config, true)
	log.Info("fresh")
	closeLog()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	if fi, err := os.Stat(p + ".1"); err != nil || fi.Size() != maxLogSize+1 {
		t.Errorf("the old log was not kept as helper.log.1: %v", err)
	}
	b, err := os.ReadFile(p)
	if err != nil || !strings.Contains(string(b), "fresh") || len(b) > 1000 {
		t.Errorf("helper.log is not a fresh file: %d bytes, %v", len(b), err)
	}
	// Under the limit it is appended to.
	log, closeLog = openLog(config, true)
	log.Info("again")
	closeLog()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	if b, _ := os.ReadFile(p); !strings.Contains(string(b), "fresh") || !strings.Contains(string(b), "again") {
		t.Errorf("not appended: %q", b)
	}
	// From a console: stderr, no file.
	other := t.TempDir()
	def := slog.Default()
	_, closeLog = openLog(filepath.Join(other, "helper.json"), false)
	closeLog()
	if _, err := os.Stat(filepath.Join(other, "helper.log")); err == nil {
		t.Error("a console run wrote helper.log")
	}
	if slog.Default() != def {
		t.Error("a console run replaced the default logger")
	}
	// A log that cannot be opened falls back to stderr and leaves the default.
	log, closeLog = openLog(filepath.Join(other, "none", "helper.json"), true)
	if log == nil {
		t.Fatal("no logger")
	}
	log.Info("to stderr")
	closeLog()
	if slog.Default() != def {
		t.Error("the default logger points at a file that is not open")
	}
}
