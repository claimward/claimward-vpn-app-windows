// SPDX-License-Identifier: BSD-3-Clause

//go:build windows

package main

import (
	"os"
	"path/filepath"
	"time"

	"github.com/claimward/claimward-vpn-client/pkg/helper"
	"github.com/go-mswin/svc"
	xsvc "golang.org/x/sys/windows/svc"
)

func absExecutable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.Abs(exe)
}

func runCommand(c command) error {
	m := manager{install: svc.Install, uninstall: svc.Uninstall, exe: absExecutable, status: svc.Status, sleep: time.Sleep, out: os.Stdout}
	switch c.name {
	case "install":
		return m.installService(c.config)
	case "uninstall":
		return m.uninstallService()
	}
	inService, err := xsvc.IsWindowsService()
	if err != nil {
		return err
	}
	log, closeLog := openLog(c.config, inService)
	defer closeLog()
	d := daemon{load: helper.LoadConfig, listen: helper.Listen, log: log}
	return runService(svc.Run, d, c.config, inService)
}
