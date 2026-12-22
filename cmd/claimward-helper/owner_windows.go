// SPDX-License-Identifier: BSD-3-Clause

//go:build windows

package main

import "golang.org/x/sys/windows"

// ownedByTrusted reports whether p is owned by SYSTEM or by the
// Administrators group.
func ownedByTrusted(p string) (bool, error) {
	sd, err := windows.GetNamedSecurityInfo(p, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return false, err
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return false, err
	}
	for _, kind := range []windows.WELL_KNOWN_SID_TYPE{windows.WinLocalSystemSid, windows.WinBuiltinAdministratorsSid} {
		sid, err := windows.CreateWellKnownSid(kind)
		if err != nil {
			return false, err
		}
		if owner.Equals(sid) {
			return true, nil
		}
	}
	return false, nil
}
