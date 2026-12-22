#Requires -RunAsAdministrator
<#
.SYNOPSIS
Installs the Claimward VPN app and its privileged helper service.

.DESCRIPTION
Run from the unpacked release folder (claimward-app.exe, claimward-helper.exe,
wintun.dll beside this script), in an elevated PowerShell:

    .\install.ps1 -Server https://vpn.example.org

It
  1. copies the programs and wintun.dll to "C:\Program Files\Claimward"
     (writable by administrators only: the service runs from there);
  2. creates the local group "Claimward Users" and adds -User to it (the
     person who will use the app; by default whoever runs this);
  3. creates C:\ProgramData\Claimward with a protected ACL (SYSTEM and
     Administrators full control, the group list/traverse only) and writes
     helper.json there, naming the servers the helper may enroll with,
     writable by SYSTEM and Administrators alone;
  4. registers and starts the ClaimwardHelper service (LocalSystem);
  5. adds a "Claimward VPN" Start Menu shortcut for all users;
  6. with -Provider, writes the app's own configuration for the current user
     (%AppData%\Claimward\config.json), unless one exists.

Group membership takes effect at the person's next sign-in to Windows: until
then the helper's socket refuses them.

.PARAMETER Server
The claimward-vpn-server URL(s) the helper may enroll with. Required on a
first install; omitted, an existing helper.json is kept.

.PARAMETER User
The account to add to "Claimward Users". Empty: add nobody.
#>
param(
    [string[]]$Server,
    [string]$User = "$env:USERDOMAIN\$env:USERNAME",
    [string]$Source = $PSScriptRoot,
    [ValidateSet('', 'github', 'oidc', 'go-authn')]
    [string]$Provider = '',
    [string]$GitHubClientId = '',
    [string]$OidcIssuer = '',
    [string]$OidcClientId = '',
    # FOR TESTS ONLY. The sc.exe to run instead of the one in the system
    # directory: a fully qualified path to a file named sc.exe, or it is refused.
    [Parameter(DontShow)]
    [string]$ScExe = '',
    # FOR TESTS ONLY. Fails the installation right after the helper is stopped.
    [Parameter(DontShow)]
    [switch]$TestFailAfterStop,
    # FOR TESTS ONLY. Fails the installation while the new files are being
    # copied (after the first one), before anything is replaced.
    [Parameter(DontShow)]
    [switch]$TestFailMidCopy,
    # FOR TESTS ONLY. Fails the installation after the previous files were set
    # aside and before the new ones are in place.
    [Parameter(DontShow)]
    [switch]$TestFailMidSwap
)

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version 3

# Judged before anything is changed, strictly: a bare or relative name would
# bring back a PATH or working-directory lookup in this elevated session. (A
# drive-letter or UNC prefix is tested rather than IsPathFullyQualified, which
# Windows PowerShell 5.1 does not have.) The tests short-circuit in this order.
if ($ScExe) {
    $scBad = $ScExe -notmatch '^([A-Za-z]:[\\/]|\\\\[^\\/?.])' -or
        $ScExe.IndexOf(':', 2) -ge 0 -or
        [System.IO.Path]::GetFileName($ScExe) -ine 'sc.exe' -or
        ((Test-Path -LiteralPath $ScExe) -and -not (Test-Path -LiteralPath $ScExe -PathType Leaf))
    if ($scBad) { throw "-ScExe must be a fully qualified path to sc.exe: $ScExe" }
}

$ServiceName = 'ClaimwardHelper'
$GroupName = 'Claimward Users'
$InstallDir = Join-Path $env:ProgramFiles 'Claimward'
$DataDir = Join-Path $env:ProgramData 'Claimward'
$HelperConfig = Join-Path $DataDir 'helper.json'
$Shortcut = Join-Path $env:ProgramData 'Microsoft\Windows\Start Menu\Programs\Claimward VPN.lnk'
$Utf8NoBom = New-Object System.Text.UTF8Encoding $false

# https only: the helper sends the person's bearer token to these servers, and
# over http anyone on the path could read it. Judged before anything is changed.
foreach ($s in @($Server)) {
    if (-not $s) { continue }
    $u = $null
    if (-not [Uri]::TryCreate($s, [UriKind]::Absolute, [ref]$u) -or $u.Scheme -ne 'https') {
        throw "-Server must be an https URL: $s"
    }
}

# C:\ProgramData is writable by every user: a directory already at $DataDir may
# be one a local user pre-created (and so owns, and can re-ACL). Refuse it
# unless SYSTEM or Administrators own it; the administrator removes it first.
function Assert-TrustedOwner([string]$Path) {
    $item = Get-Item -LiteralPath $Path -Force -ErrorAction SilentlyContinue
    if (-not $item) { return }
    if ($item.Attributes -band [IO.FileAttributes]::ReparsePoint) {
        throw "$Path is a reparse point (link): remove it and run the installer again"
    }
    $owner = (Get-Acl -LiteralPath $Path).GetOwner([System.Security.Principal.SecurityIdentifier]).Value
    # S-1-5-18 SYSTEM, S-1-5-32-544 Administrators
    if ($owner -ne 'S-1-5-18' -and $owner -ne 'S-1-5-32-544') {
        throw "$Path exists and is owned by $owner, not SYSTEM or Administrators: inspect and remove it, then run the installer again"
    }
}

# Removes a directory tree this installer made or moved. Ownership and
# reparse-point checks come first (Assert-TrustedOwner: a link, or a directory
# of another owner, is refused and nothing is removed), and the removal itself
# never follows a link found inside: such a link is deleted, not entered.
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

# A directory is renamed, never copied: Move-Item falls back to copy-then-delete
# when the rename is refused (a file held open inside), which leaves a second
# copy behind and a half-deleted original. Directory.Move fails cleanly instead.
function Move-Dir([string]$From, [string]$To) {
    [System.IO.Directory]::Move($From, $To)
}

function Set-Sddl([string]$Path, [string]$Sddl) {
    $acl = Get-Acl -LiteralPath $Path
    $acl.SetSecurityDescriptorSddlForm($Sddl)
    Set-Acl -LiteralPath $Path -AclObject $acl
}

# 1. The programs.
$files = 'claimward-app.exe', 'claimward-helper.exe', 'wintun.dll'
foreach ($f in $files) {
    if (-not (Test-Path -LiteralPath (Join-Path $Source $f))) { throw "$f is missing from $Source" }
}
$existing = Get-Service -Name $ServiceName -ErrorAction SilentlyContinue

# The new set is copied into a staging directory next to the install directory
# and swapped in as a whole, the previous set being kept aside until then: a
# helper restarted after a failure always runs ONE consistent version.
$Staging = "$InstallDir.new"
$Backup = "$InstallDir.old"
# What an interrupted earlier run may have left: a set put aside and never
# put back is the installed one; anything else is discarded.
if ((Test-Path -LiteralPath $Backup) -and -not (Test-Path -LiteralPath $InstallDir)) {
    Assert-TrustedOwner $Backup
    Move-Dir $Backup $InstallDir
}
foreach ($d in $Staging, $Backup) { Remove-TrustedTree $d }
$stoppedByUs = $false
$setAside = $false
$swapped = $false
try {
New-Item -ItemType Directory -Path $Staging | Out-Null
$copied = 0
foreach ($f in $files + 'LICENSE', 'wintun-LICENSE.txt', 'README.md', 'uninstall.ps1') {
    $p = Join-Path $Source $f
    if (Test-Path -LiteralPath $p) { Copy-Item -LiteralPath $p -Destination $Staging -Force }
    $copied++
    if ($TestFailMidCopy -and $copied -eq 1) { throw 'test seam: forced failure in the middle of the copy' }
}
# The state is read again here: the copy took time, and the service may have
# been stopped or removed meanwhile.
$current = Get-Service -Name $ServiceName -ErrorAction SilentlyContinue
if ($current -and $current.Status -ne 'Stopped') {
    Write-Host "Stopping $ServiceName to replace it"
    # Set before the stop: a stop that fails after the service has stopped
    # must still be followed by a start.
    $stoppedByUs = $true
    Stop-Service -Name $ServiceName -Force
    if ($TestFailAfterStop) { throw 'test seam: forced failure after the stop' }
}
if (Test-Path -LiteralPath $InstallDir) {
    Move-Dir $InstallDir $Backup
    $setAside = $true
}
if ($TestFailMidSwap) { throw 'test seam: forced failure in the middle of the swap' }
Move-Dir $Staging $InstallDir
$swapped = $true
if (Test-Path -LiteralPath $Backup) {
    try { Remove-TrustedTree $Backup } catch { Write-Warning "could not remove $Backup`: $_" }
}

# 2. The group allowed to use the helper's socket.
if (-not (Get-LocalGroup -Name $GroupName -ErrorAction SilentlyContinue)) {
    New-LocalGroup -Name $GroupName -Description 'May use the Claimward VPN helper' | Out-Null
    Write-Host "Created the local group '$GroupName'"
}
if ($User) {
    $members = @(Get-LocalGroupMember -Group $GroupName -ErrorAction SilentlyContinue | ForEach-Object { $_.Name })
    if ($members -notcontains $User) {
        Add-LocalGroupMember -Group $GroupName -Member $User
        Write-Host "Added $User to '$GroupName': it takes effect at their next sign-in to Windows"
    }
}
$groupSid = (Get-LocalGroup -Name $GroupName).SID.Value

# 3. The helper's directory and configuration. The helper sets the same ACL
# itself when it starts (owned by SYSTEM then); this makes helper.json safe
# from the moment it is written.
$dataSddl = "O:BAG:SYD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;;0x1200a9;;;$groupSid)"
Assert-TrustedOwner $DataDir
if (-not (Test-Path -LiteralPath $DataDir)) {
    # Created with its ACL, not given it afterwards.
    $sec = New-Object System.Security.AccessControl.DirectorySecurity
    $sec.SetSecurityDescriptorSddlForm($dataSddl)
    $di = New-Object System.IO.DirectoryInfo $DataDir
    if ($PSVersionTable.PSEdition -eq 'Core') { [System.IO.FileSystemAclExtensions]::Create($di, $sec) } else { $di.Create($sec) }
}
Assert-TrustedOwner $DataDir
Set-Sddl $DataDir $dataSddl
if ($Server) {
    $json = ConvertTo-Json -InputObject @{ servers = @($Server) }
    [System.IO.File]::WriteAllText($HelperConfig, $json, $Utf8NoBom)
    Write-Host "Wrote $HelperConfig"
} elseif (-not (Test-Path -LiteralPath $HelperConfig)) {
    throw "$HelperConfig does not exist: pass -Server https://your-claimward-server"
}
Set-Sddl $HelperConfig 'O:BAG:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)'

# 4. The service.
$helperExe = Join-Path $InstallDir 'claimward-helper.exe'
if (-not $existing) {
    # An event-log source left by a service removed without the helper is
    # adopted by install when it holds exactly what install writes, and refused
    # (and left alone) when it differs.
    & $helperExe install -config $HelperConfig
    if ($LASTEXITCODE -ne 0) { throw "claimward-helper install failed ($LASTEXITCODE)" }
} else {
    # An existing service keeps its registration, except that releases up to
    # v0.8.5 never set the flag that applies the restart actions to a stop with
    # a non-zero exit code (a handler error, such as a configuration that does
    # not load). Set it, so that an upgraded service restarts like a new one.
    # sc.exe is taken from the system directory, not from PATH, in this
    # elevated session (-ScExe is a test seam).
    $sc = if ($ScExe) { $ScExe } else { Join-Path ([Environment]::SystemDirectory) 'sc.exe' }
    & $sc failureflag $ServiceName 1 | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "sc.exe failureflag $ServiceName failed ($LASTEXITCODE); the service is started without the restart flag" }
}
Start-Service -Name $ServiceName
} finally {
    # Whatever failed (the copy, the swap, the ACLs, the configuration, sc.exe
    # that cannot be launched), first the previous set is put back if the swap
    # did not complete, then the helper that was running is started again. A
    # failure of either is only a warning, so that the original error is the
    # one rethrown.
    if ($setAside -and -not $swapped) {
        try {
            Remove-TrustedTree $InstallDir
            Move-Dir $Backup $InstallDir
        } catch { Write-Warning "could not put the previous files back from $Backup`: $_" }
    }
    if (Get-Item -LiteralPath $Staging -Force -ErrorAction SilentlyContinue) {
        try { Remove-TrustedTree $Staging } catch { Write-Warning "could not remove $Staging`: $_" }
    }
    if ($stoppedByUs) {
        try { Start-Service -Name $ServiceName } catch { Write-Warning "could not restart $ServiceName`: $_" }
    }
}
Write-Host "$ServiceName is $((Get-Service -Name $ServiceName).Status)"

# 5. The Start Menu shortcut.
$shell = New-Object -ComObject WScript.Shell
$lnk = $shell.CreateShortcut($Shortcut)
$lnk.TargetPath = Join-Path $InstallDir 'claimward-app.exe'
$lnk.WorkingDirectory = $InstallDir
$lnk.Description = 'Claimward VPN'
$lnk.Save()
Write-Host "Added the Start Menu shortcut $Shortcut"

# 6. The app's own configuration, for the current user.
if ($Provider) {
    $appDir = Join-Path $env:APPDATA 'Claimward'
    $appConfig = Join-Path $appDir 'config.json'
    if (Test-Path -LiteralPath $appConfig) {
        Write-Host "Kept the existing $appConfig"
    } else {
        New-Item -ItemType Directory -Force -Path $appDir | Out-Null
        $cfg = [ordered]@{
            server_url       = @($Server)[0]
            provider         = $Provider
            github_client_id = $GitHubClientId
            oidc_issuer      = $OidcIssuer
            oidc_client_id   = $OidcClientId
        }
        [System.IO.File]::WriteAllText($appConfig, (ConvertTo-Json -InputObject $cfg), $Utf8NoBom)
        Write-Host "Wrote $appConfig"
    }
}
Write-Host 'Claimward VPN is installed. Start it from the Start Menu.'
