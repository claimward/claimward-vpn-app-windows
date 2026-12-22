// SPDX-License-Identifier: BSD-3-Clause

//go:build !windows

package main

// ownedByTrusted: the owner check is a Windows one; the service only runs
// there, so elsewhere every path is accepted and only the file type is judged.
func ownedByTrusted(string) (bool, error) { return true, nil }
