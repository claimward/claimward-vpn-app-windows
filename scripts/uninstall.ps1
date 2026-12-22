#Requires -RunAsAdministrator
<#
.SYNOPSIS
Removes the Claimward VPN app and its helper service.

.DESCRIPTION
Stops and removes the ClaimwardHelper service (which takes the tunnel down),
the Start Menu shortcut and "C:\Program Files\Claimward". With -RemoveData it
also removes C:\ProgramData\Claimward (helper.json, the log) and the local
group "Claimward Users". Each person's own settings and session under
%AppData%\Claimward are theirs and are left alone.
#>
param([switch]$RemoveData)

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version 3

$InstallDir = Join-Path $env:ProgramFiles 'Claimward'
$helperExe = Join-Path $InstallDir 'claimward-helper.exe'

# The event-log source svc registers for the service. A service removed without
# the helper (the sc.exe fallback below, or an older uninstall.ps1) leaves it
# behind (the next install would adopt it). It is removed only when the
# service does not exist and the key holds exactly the values svc writes, and
# nothing else. This is the only copy of this check: install adopts such a
# source by itself.
function Remove-OrphanEventSource([string]$Name) {
    if (Get-Service -Name $Name -ErrorAction SilentlyContinue) { return }
    $path = "HKLM:\SYSTEM\CurrentControlSet\Services\EventLog\Application\$Name"
    if (-not (Test-Path -LiteralPath $path)) { return }
    $key = Get-Item -LiteralPath $path
    $names = @($key.GetValueNames() | Sort-Object)
    $ours = ($names -join ',') -eq 'CustomSource,EventMessageFile,TypesSupported' `
        -and $key.SubKeyCount -eq 0 `
        -and $key.GetValue('CustomSource') -eq 1 `
        -and $key.GetValue('TypesSupported') -eq 7 `
        -and $key.GetValue('EventMessageFile', '', 'DoNotExpandEnvironmentNames') -eq '%SystemRoot%\System32\EventCreate.exe'
    if (-not $ours) {
        Write-Warning "Left $path alone: its values are not the ones the helper writes"
        return
    }
    Remove-Item -LiteralPath $path
    Write-Host "Removed the event-log source $Name left by a service that no longer exists"
}

# Ownership and reparse-point checks before a removal; a link found inside a
# tree is deleted, never entered. The same functions are in install.ps1.
function Assert-TrustedOwner([string]$Path) {
    $item = Get-Item -LiteralPath $Path -Force -ErrorAction SilentlyContinue
    if (-not $item) { return }
    if ($item.Attributes -band [IO.FileAttributes]::ReparsePoint) {
        throw "$Path is a reparse point (link): remove it by hand"
    }
    $owner = (Get-Acl -LiteralPath $Path).GetOwner([System.Security.Principal.SecurityIdentifier]).Value
    # S-1-5-18 SYSTEM, S-1-5-32-544 Administrators
    if ($owner -ne 'S-1-5-18' -and $owner -ne 'S-1-5-32-544') {
        throw "$Path is owned by $owner, not SYSTEM or Administrators: inspect and remove it by hand"
    }
}
function Remove-Tree([string]$Path) {
    foreach ($e in [System.IO.Directory]::GetFileSystemEntries($Path)) {
        $a = [System.IO.File]::GetAttributes($e)
        $isDir = [bool]($a -band [System.IO.FileAttributes]::Directory)
        if ($a -band [System.IO.FileAttributes]::ReparsePoint) {
            if ($isDir) { [System.IO.Directory]::Delete($e) } else { [System.IO.File]::Delete($e) }
        } elseif ($isDir) {
            Remove-Tree $e
        } else {
            [System.IO.File]::SetAttributes($e, [System.IO.FileAttributes]::Normal)
            [System.IO.File]::Delete($e)
        }
    }
    [System.IO.Directory]::Delete($Path)
}
function Remove-TrustedTree([string]$Path) {
    if (-not (Get-Item -LiteralPath $Path -Force -ErrorAction SilentlyContinue)) { return }
    Assert-TrustedOwner $Path
    Remove-Tree $Path
}

if (Get-Service -Name 'ClaimwardHelper' -ErrorAction SilentlyContinue) {
    if (Test-Path -LiteralPath $helperExe) {
        & $helperExe uninstall
        if ($LASTEXITCODE -ne 0) { throw "claimward-helper uninstall failed ($LASTEXITCODE); if the service is stuck stopping, end claimward-helper.exe in Task Manager (or restart Windows) and run this script again" }
    } else {
        Stop-Service -Name 'ClaimwardHelper' -Force
        & (Join-Path ([Environment]::SystemDirectory) 'sc.exe') delete ClaimwardHelper | Out-Null
    }
}
Remove-OrphanEventSource 'ClaimwardHelper'
Get-Process -Name 'claimward-app' -ErrorAction SilentlyContinue | Stop-Process -Force
Remove-Item -LiteralPath (Join-Path $env:ProgramData 'Microsoft\Windows\Start Menu\Programs\Claimward VPN.lnk') -ErrorAction SilentlyContinue
# The install directory and the two an interrupted install can leave beside it.
# Each is removed only after its ownership and reparse-point checks; one that
# fails them, or cannot be removed (the uninstaller may be running from the
# folder it removes), is reported and left.
$removalFailed = $false
$toRemove = @($InstallDir, "$InstallDir.old", "$InstallDir.new")
if ($RemoveData) { $toRemove += Join-Path $env:ProgramData 'Claimward' }
foreach ($d in $toRemove) {
    try { Remove-TrustedTree $d } catch { $removalFailed = $true; Write-Warning "left $d`: $_" }
}
if ($RemoveData) {
    Remove-LocalGroup -Name 'Claimward Users' -ErrorAction SilentlyContinue
}
if ($removalFailed) { throw 'Claimward VPN is removed except what the warnings above name' }
Write-Host 'Claimward VPN is removed.'
