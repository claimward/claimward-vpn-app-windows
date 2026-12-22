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
# The uninstaller may be running from the folder it removes: copy it out first if so.
Remove-Item -LiteralPath $InstallDir -Recurse -Force -ErrorAction SilentlyContinue
if ($RemoveData) {
    Remove-Item -LiteralPath (Join-Path $env:ProgramData 'Claimward') -Recurse -Force -ErrorAction SilentlyContinue
    Remove-LocalGroup -Name 'Claimward Users' -ErrorAction SilentlyContinue
}
Write-Host 'Claimward VPN is removed.'
