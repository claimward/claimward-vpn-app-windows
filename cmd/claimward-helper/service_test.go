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
	"os/exec"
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
	if !reflect.DeepEqual(c.Recovery.Actions, want) || c.Recovery.ResetPeriod != 24*time.Hour || c.Recovery.Disabled || c.Recovery.CrashOnly {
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

func TestUninstallService(t *testing.T) {
	var name string
	var timeout time.Duration
	var out bytes.Buffer
	m := manager{uninstall: func(n string, d time.Duration) error { name, timeout = n, d; return nil }, out: &out}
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

// A stop timeout inside uninstall (svc waits for a service that is stopping)
// says the service is still there, and the way out.
func TestUninstallTimeoutNamesTheWayOut(t *testing.T) {
	m := manager{uninstall: func(string, time.Duration) error { return svc.ErrTimeout }, out: io.Discard}
	err := m.uninstallService()
	if !errors.Is(err, svc.ErrTimeout) || !strings.Contains(err.Error(), "was not removed") || !strings.Contains(err.Error(), "Task Manager") {
		t.Errorf("timeout: %v", err)
	}
}

// A panic anywhere in the handler, the start included, is logged with its
// stack and ends the process with exit code 2 instead of a clean stop. The
// log names the type of the panic value and never the value itself.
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
			out := buf.String()
			if !strings.Contains(out, "panic_type=string") || !strings.Contains(out, "stack=") || !strings.Contains(out, "service_test.go") {
				t.Errorf("log lacks the panic type or its stack: %q", out)
			}
			if strings.Contains(out, "boom in load") {
				t.Errorf("the panic value is in the log: %q", out)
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
	if code != 2 || !strings.Contains(buf.String(), "panic_type=string") || strings.Contains(buf.String(), "boom in ready") {
		t.Errorf("exit %d, log %q", code, buf.String())
	}
	if !strings.Contains(buf.String(), "claimward-helper stopped") {
		t.Errorf("the crash did not take the daemon down: %q", buf.String())
	}
	if helperclient.New(sock).Available() {
		t.Error("the socket still answers after the crash")
	}
}

// A panic while the service is being stopped on request is logged and returned
// as an error: the process is not ended with exit code 2, because the
// operator asked for the stop (svc tells the SCM exit code 0).
func TestHandlerPanicDuringARequestedStop(t *testing.T) {
	var buf bytes.Buffer
	dir := shortDir(t)
	d := testDaemon(t, filepath.Join(dir, "h.sock"), slog.New(slog.NewTextHandler(&buf, nil)))
	d.exit = func(c int) { t.Errorf("a requested stop ended the process with %d", c) }
	// A listener whose Close panics stands for a failing shutdown.
	d.listen = func(s, _ string) (net.Listener, error) { return &panicCloseListener{Listener: mustListen(t, s)}, nil }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := d.handler("x")(ctx, func() {})
	if err == nil || !strings.Contains(err.Error(), "panic while stopping") {
		t.Errorf("returned %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "panic_type=string") || !strings.Contains(out, "stack=") || strings.Contains(out, "boom in close") {
		t.Errorf("log %q", out)
	}
}

// shortDir is a directory whose path leaves room for a unix socket name.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "cwd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

type panicCloseListener struct{ net.Listener }

func (l *panicCloseListener) Close() error { l.Listener.Close(); panic("boom in close") }

func mustListen(t *testing.T, sock string) net.Listener {
	t.Helper()
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

// A panic in the goroutine that serves is a crash as well: it is logged, the
// socket is closed and the process ends with exit code 2.
func TestServePanicIsACrash(t *testing.T) {
	dir := shortDir(t)
	sock := filepath.Join(dir, "h.sock")
	var buf bytes.Buffer
	d := testDaemon(t, sock, slog.New(slog.NewTextHandler(&buf, nil)))
	exited := make(chan int, 1)
	d.exit = func(c int) { exited <- c }
	d.listen = func(s, _ string) (net.Listener, error) { return &panicAcceptListener{Listener: mustListen(t, s)}, nil }
	stop, _, err := d.start("x")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case c := <-exited:
		if c != 2 {
			t.Errorf("exit code %d", c)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a panic in Serve did not end the process")
	}
	_ = stop
	if out := buf.String(); !strings.Contains(out, "panic_type=string") || strings.Contains(out, "boom in accept") {
		t.Errorf("log %q", out)
	}
}

type failAcceptListener struct{ net.Listener }

func (l *failAcceptListener) Accept() (net.Conn, error) { return nil, errors.New("accept broke") }

// A serve that fails on its own ends the handler with an error, without
// waiting for a stop: the Service Control Manager must see a failure, not a
// service that only looks running.
func TestServeFailureEndsTheHandlerWithAnError(t *testing.T) {
	dir := shortDir(t)
	sock := filepath.Join(dir, "h.sock")
	var buf bytes.Buffer
	d := testDaemon(t, sock, slog.New(slog.NewTextHandler(&buf, nil)))
	d.listen = func(s, _ string) (net.Listener, error) { return &failAcceptListener{Listener: mustListen(t, s)}, nil }
	done := make(chan error, 1)
	go func() { done <- d.handler("x")(context.Background(), func() {}) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "stopped serving") || !strings.Contains(err.Error(), "accept broke") {
			t.Errorf("returned %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a failed Serve left the handler waiting")
	}
}

type panicAcceptListener struct{ net.Listener }

func (l *panicAcceptListener) Accept() (net.Conn, error) { panic("boom in accept") }

// A stop that hangs does not keep a crashing process alive, and one that
// panics does not either; a stop that works is called once.
func TestCrashStopsTheTunnelBounded(t *testing.T) {
	var buf bytes.Buffer
	codes := 0
	d := daemon{log: slog.New(slog.NewTextHandler(&buf, nil)), exit: func(int) { codes++ }, stopWait: 50 * time.Millisecond}
	calls := 0
	d.crash("x", func() { calls++ })
	if calls != 1 || codes != 1 {
		t.Errorf("stop called %d times, exit %d", calls, codes)
	}
	release := make(chan struct{})
	defer close(release)
	start := time.Now()
	d.crash("x", func() { <-release })
	if time.Since(start) > 5*time.Second || codes != 2 {
		t.Errorf("a hanging stop held the crash %v, exits %d", time.Since(start), codes)
	}
	d.crash("x", func() { panic("boom in stop") })
	if codes != 3 || strings.Contains(buf.String(), "boom in stop") {
		t.Errorf("a panicking stop: exits %d, log %q", codes, buf.String())
	}
}

// With no exit function the crash ends the real process with exit code 2:
// the test binary runs itself and looks at how it died.
func TestCrashEndsTheProcessWithCode2(t *testing.T) {
	if os.Getenv("CLAIMWARD_TEST_CRASH") == "1" {
		d := daemon{log: slog.New(slog.NewTextHandler(os.Stderr, nil))}
		d.crash("secret-token-value", nil)
		os.Exit(0) // not reached: crash ended the process
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestCrashEndsTheProcessWithCode2$")
	cmd.Env = append(os.Environ(), "CLAIMWARD_TEST_CRASH=1")
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 2 {
		t.Fatalf("exit: %v, output %q", err, out)
	}
	if !strings.Contains(string(out), "panic_type=string") || strings.Contains(string(out), "secret-token-value") {
		t.Errorf("output %q", out)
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

// A log path that is a link, or a file of an untrusted owner, is not written
// to: the log goes to stderr and the target is left alone.
func TestOpenLogRefusesAnUntrustedPath(t *testing.T) {
	defer func() { slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil))) }()
	dir := t.TempDir()
	config := filepath.Join(dir, "helper.json")
	target := filepath.Join(dir, "target.txt")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "helper.log")
	if err := os.Symlink(target, p); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	def := slog.Default()
	log, closeLog := openLog(config, true)
	log.Info("must not land in the target")
	closeLog()
	if b, _ := os.ReadFile(target); string(b) != "keep" {
		t.Errorf("the link target was written: %q", b)
	}
	if slog.Default() != def {
		t.Error("the default logger was replaced by a refused log")
	}
	// A regular file of an untrusted owner is refused too.
	os.Remove(p)
	if err := os.WriteFile(p, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	saved := ownerCheck
	defer func() { ownerCheck = saved }()
	ownerCheck = func(string) (bool, error) { return false, nil }
	log, closeLog = openLog(config, true)
	log.Info("must not land in the log")
	closeLog()
	if b, _ := os.ReadFile(p); string(b) != "old\n" {
		t.Errorf("an untrusted log was written: %q", b)
	}
	ownerCheck = func(string) (bool, error) { return false, errors.New("unreadable") }
	if logPathTrusted(p) {
		t.Error("an unreadable owner was trusted")
	}
	ownerCheck = func(string) (bool, error) { return true, nil }
	if !logPathTrusted(p) || !logPathTrusted(filepath.Join(dir, "absent.log")) {
		t.Error("a trusted regular file or an absent path was refused")
	}
}

func TestOpenLogRotatesPast10MB(t *testing.T) {
	saved := ownerCheck
	defer func() { ownerCheck = saved }()
	ownerCheck = func(string) (bool, error) { return true, nil }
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
