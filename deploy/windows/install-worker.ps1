<#
.SYNOPSIS
  Install the energon worker for the current Windows user.

.DESCRIPTION
  Copies energon-worker.exe to %LOCALAPPDATA%\energon, writes worker.conf, and
  registers a scheduled task that starts the worker hidden at logon and
  restarts it if it stops. The worker must run inside the user's desktop
  session (not as a service) to see keyboard/mouse idle time and full-screen
  games.

  Needs Docker Desktop with the WSL 2 backend (and, for GPU jobs, a current
  NVIDIA driver; Docker Desktop passes the GPU through with --gpus all).

.EXAMPLE
  # Download from the hub and install (run in the user's own PowerShell, not as admin):
  iwr http://HUB:8090/downloads/install-worker.ps1 -OutFile install-worker.ps1
  powershell -ExecutionPolicy Bypass -File .\install-worker.ps1 -HubUrl http://HUB:8090 -Token TOKEN -Name blaster

.EXAMPLE
  # Remove it again:
  powershell -ExecutionPolicy Bypass -File .\install-worker.ps1 -Uninstall
#>
param(
    [string]$HubUrl,
    [string]$Token,
    [string]$Name = $env:COMPUTERNAME.ToLower(),
    [string]$Exe,                # a local energon-worker.exe; default: download from the hub
    [switch]$Uninstall
)
$ErrorActionPreference = 'Stop'
$dir = Join-Path $env:LOCALAPPDATA 'energon'
$task = 'energon-worker'

if ($Uninstall) {
    Stop-ScheduledTask -TaskName $task -ErrorAction SilentlyContinue
    Unregister-ScheduledTask -TaskName $task -Confirm:$false -ErrorAction SilentlyContinue
    Get-Process energon-worker -ErrorAction SilentlyContinue | Stop-Process -Force
    Write-Host "Removed the $task task. Config, cache and logs remain in $dir (delete it to remove models too)."
    return
}
if (-not $HubUrl -or -not $Token) { throw 'Give -HubUrl and -Token (from the hub''s Workers page).' }
$HubUrl = $HubUrl.TrimEnd('/')

if (-not (Get-Command docker -ErrorAction SilentlyContinue)) {
    throw 'docker was not found. Install Docker Desktop (WSL 2 backend), start it once, then run this again.'
}
docker info --format '{{.ServerVersion}}' *> $null
if ($LASTEXITCODE -ne 0) { Write-Warning 'Docker Desktop is installed but not running. Set it to start at sign-in (Settings > General).' }

New-Item -ItemType Directory -Force -Path $dir | Out-Null
$dest = Join-Path $dir 'energon-worker.exe'
Get-Process energon-worker -ErrorAction SilentlyContinue | Stop-Process -Force
if ($Exe) {
    Copy-Item -Force $Exe $dest
} else {
    Invoke-WebRequest -UseBasicParsing "$HubUrl/downloads/energon-worker.exe" -OutFile $dest
}

$conf = Join-Path $dir 'worker.conf'
if (Test-Path $conf) {
    Write-Host "Keeping the existing $conf"
} else {
    @"
hub_url = $HubUrl
token = $Token
name = $Name
runtime = docker
gpu_args = --gpus all
# Full-screen games already count as busy. Add launchers or games that run
# windowed or with a gamepad only (gamepads do not reset the idle timer):
#busy_processes = steam.exe, EpicGamesLauncher.exe
"@ | Set-Content -Encoding ascii $conf
    # The token is a secret: only this user may read the file.
    icacls $conf /inheritance:r /grant:r "$($env:USERNAME):(R,W)" | Out-Null
}

$user = "$env:USERDOMAIN\$env:USERNAME"
$action = New-ScheduledTaskAction -Execute $dest -WorkingDirectory $dir
$trigger = New-ScheduledTaskTrigger -AtLogOn -User $user
$settings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries `
    -ExecutionTimeLimit ([TimeSpan]::Zero) -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1) `
    -MultipleInstances IgnoreNew -StartWhenAvailable
$principal = New-ScheduledTaskPrincipal -UserId $user -LogonType Interactive -RunLevel Limited
Register-ScheduledTask -TaskName $task -Action $action -Trigger $trigger -Settings $settings -Principal $principal -Force | Out-Null
Start-ScheduledTask -TaskName $task

Start-Sleep -Seconds 2
& $dest status | Out-Host   # piping makes PowerShell wait for a GUI-subsystem exe and show its output
Write-Host ""
Write-Host "Installed. The worker starts at each sign-in of $user; its log is $dir\worker.log"
Write-Host "Pause it any time with:  & '$dest' hold | Out-Host      (and release)"
