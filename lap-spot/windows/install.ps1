# Install the Triage spot on a Windows computer as a service.
#
# Joined to a core, with the values the core shows for a new host key:
#   powershell -ExecutionPolicy Bypass -File install.ps1 -Core <core-host> `
#     -Ca SHA256:<fingerprint> -Tenant <tenant-id> -Name <name> -Key tak_<id>_<secret>
#
# A laptop of a fleet reports over OTLP to a receiver instead (no connection
# held to the core). The core signs the laptop's certificate: the same command
# installs every laptop, with the core's address and the workspace's devices
# key (a key of kind "devices", with one use for each laptop). The core is
# reached at the same address unless -Core names another. Add
# -Ca SHA256:<fp>, the core's CA, to take no certificate another CA signed:
#   powershell -ExecutionPolicy Bypass -File install.ps1 -Otlp <host:port> -TokenFile <file> [-Name <name>]
# The key is read from the file, or from the first line of the standard
# input with -TokenStdin in place of -TokenFile. -Token <key> still works but puts the key in
# the process list for as long as the command runs: do not use it.
# Or, with a certificate issued for this laptop (the core renews
# one it signed): -Otlp <host:port> -Cert <file> -CertKey <file>
#
# On its own, to try it, with a local page at http://127.0.0.1:8088 :
#   powershell -ExecutionPolicy Bypass -File install.ps1
#
# -Owner <address> names the person the computer belongs to, so that their own
# spot looks after it; -Owner auto takes the person who joined the computer to
# the company's directory (Entra ID).
# -Update puts this kit's program in place of the installed one and changes
# nothing else: the computer keeps its settings and its certificate.
#
# Run it in an elevated PowerShell.
#Requires -RunAsAdministrator
param(
  [string]$Core,
  [string]$Ca,
  [string]$Tenant,
  [string]$Name,
  [string]$Key,
  # OTLP receiver (host:port) and this computer's client certificate files.
  [string]$Otlp,
  [string]$Cert,
  [string]$CertKey,
  [string]$Token,
  [string]$TokenFile,
  # The first line of the standard input holds the key.
  [switch]$TokenStdin,
  [string]$Owner,
  [switch]$Update,
  # What is sent: full, or critical for only what a prognosis is made from.
  [ValidateSet('', 'full', 'critical')][string]$Telemetry = '',
  # Address of the local page; empty turns it off. It has no sign-in.
  [string]$Ui,
  [string]$Binary = (Join-Path $PSScriptRoot 'triage-spot.exe')
)
$ErrorActionPreference = 'Stop'

$service = 'triage-spot'
$programs = Join-Path $env:ProgramFiles $service
$data = Join-Path $env:ProgramData $service
$join = Join-Path $data 'join'
$exe = Join-Path $programs 'triage-spot.exe'

if (-not (Test-Path $Binary)) { throw "no agent binary at $Binary" }
if ($Update) {
  if (-not (Get-Service -Name $service -ErrorAction SilentlyContinue)) { throw 'nothing to update: the spot is not installed' }
  Stop-Service -Name $service -Force
  Copy-Item -Force -Path $Binary -Destination $exe
  Start-Service -Name $service
  Write-Host "triage-spot is updated and started. Log: $(Join-Path $data 'agent.log')"
  return
}
if (@($Token, $TokenFile, $TokenStdin.IsPresent).Where({ $_ }).Count -gt 1) { throw '-Token, -TokenFile and -TokenStdin are exclusive' }
if ($Token) { Write-Warning '-Token puts the token in the process list; use -TokenFile or -TokenStdin' }
if ($TokenFile -or $TokenStdin) {
  if ($TokenStdin) {
    $Token = [Console]::In.ReadLine()
  } else {
    if (-not (Test-Path $TokenFile)) { throw "no token file $TokenFile" }
    $Token = (Get-Content -LiteralPath $TokenFile -TotalCount 1)
  }
  # A line ending of another system, or a space after the token, is not part of it.
  $Token = "$Token".TrimEnd()
  if (-not $Token) { throw 'the token is empty' }
}
if ($Token -match '\s') { throw 'the token holds a space' }
if ($Otlp) {
  if ($Key -or $Tenant) { throw '-Otlp takes no -Key or -Tenant' }
  if ($Ca -and $Ca -cnotmatch '^SHA256:[0-9a-fA-F]{64}$') { throw '-Ca must be SHA256:<64 hex digits>' }
  if ($Token) {
    # The name the service will use: the one given, else the computer's, in lowercase.
    $device = if ($Name) { $Name } else { ([System.Net.Dns]::GetHostName() -split '\.')[0] }
    $device = $device.Trim().ToLowerInvariant()
    if ($device.Length -gt 253 -or $device -cnotmatch '^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$') {
      throw "the name $device cannot be enrolled (letters, digits, dots and dashes, beginning and ending with a letter or a digit): pass -Name"
    }
  }
  if ($Core -match '\s') { throw '-Core holds a space' }
  if ($Owner -and -not $Token) { throw '-Owner goes with the key of -TokenFile or -TokenStdin' }
  if ($Owner -eq 'auto') {
    $Owner = @(Get-ChildItem 'HKLM:\SYSTEM\CurrentControlSet\Control\CloudDomainJoin\JoinInfo' -ErrorAction SilentlyContinue |
      ForEach-Object { $_.GetValue('UserEmail') } | Where-Object { $_ }) | Select-Object -First 1
    if (-not $Owner) { Write-Warning 'the directory names no owner; installing without one' }
  }
  if ($Owner -and ($Owner.Length -gt 200 -or $Owner -cnotmatch '^[A-Za-z0-9][A-Za-z0-9@._:+-]*$')) { throw '-Owner is one person''s address or sign-in name' }
  if (-not $Token -and (-not $Cert -or -not $CertKey -or -not (Test-Path $Cert) -or -not (Test-Path $CertKey))) {
    throw '-Otlp needs -TokenFile or -TokenStdin, or -Cert and -CertKey, the files of this computer''s client certificate'
  }
  if ($Otlp -notlike '*:*') { throw '-Otlp is <host>:<port>' }
  # Over OTLP a computer reports its parts, which is what critical sends.
  if ($Telemetry -and $Telemetry -ne 'critical') { throw '-Otlp sends critical telemetry only' }
  $Telemetry = 'critical'
}
if (-not $Telemetry) { $Telemetry = 'full' }
if ($Otlp) {
} elseif ($Core) {
  if (-not $Ca -or -not $Tenant -or -not $Name) { throw '-Core needs -Ca, -Tenant and -Name' }
  if ($Ca -cnotmatch '^SHA256:[0-9a-fA-F]{64}$') { throw '-Ca must be SHA256:<64 hex digits>' }
  if ($Key -and $Key -notlike 'tak_*_*') { throw '-Key must be an agent key (tak_...)' }
} elseif (-not $PSBoundParameters.ContainsKey('Ui')) {
  $Ui = '127.0.0.1:8088'
}

if (Get-Service -Name $service -ErrorAction SilentlyContinue) {
  Stop-Service -Name $service -Force -ErrorAction SilentlyContinue
  & sc.exe delete $service | Out-Null
  for ($i = 0; $i -lt 30 -and (Get-Service -Name $service -ErrorAction SilentlyContinue); $i++) { Start-Sleep -Seconds 1 }
}

New-Item -ItemType Directory -Force -Path $programs, $join | Out-Null
Copy-Item -Force -Path $Binary -Destination $exe

# The data folder holds the agent's private key: administrators and the
# system only. SIDs, so this works in every language of Windows.
& icacls.exe $data /setowner '*S-1-5-32-544' /T /Q | Out-Null
& icacls.exe $data /inheritance:r /grant:r '*S-1-5-18:(OI)(CI)F' '*S-1-5-32-544:(OI)(CI)F' /Q | Out-Null
if ($LASTEXITCODE -ne 0) { throw "could not protect $data" }

if ($Otlp) {
  $otlpDir = Join-Path $data 'otlp'
  New-Item -ItemType Directory -Force -Path $otlpDir | Out-Null
  # A pair left half written by the service would replace the one that comes.
  Remove-Item -Force -ErrorAction SilentlyContinue (Join-Path $otlpDir 'tls.crt.next'), (Join-Path $otlpDir 'tls.key.next'), (Join-Path $otlpDir 'tls.key.pending')
  if ($Token) {
    Remove-Item -Force -ErrorAction SilentlyContinue (Join-Path $otlpDir 'tls.crt'), (Join-Path $otlpDir 'tls.key')
    [IO.File]::WriteAllText((Join-Path $otlpDir 'fleet.token'), "$Token`n")
  } else {
    Copy-Item -Force -Path $Cert -Destination (Join-Path $otlpDir 'tls.crt')
    Copy-Item -Force -Path $CertKey -Destination (Join-Path $otlpDir 'tls.key')
  }
  Remove-Item -Force -ErrorAction SilentlyContinue (Join-Path $join 'enroll.key')
}
if ($Key) { [IO.File]::WriteAllText((Join-Path $join 'enroll.key'), "$Key`n") }

$arguments = @('--mode=host', "--log-file=`"$(Join-Path $data 'agent.log')`"", '--use-metrics-enabled',
  '--log-metrics-enabled', '--red-metrics-enabled', "--host-telemetry=$Telemetry")
if ($Core -and -not $Otlp) {
  $arguments += "--triage-endpoint=wss://$Core/events/ws", "--target-tenant=$Tenant",
    "--join-ca-fingerprint=$Ca", "--cluster-name=$Name", "--join-state-dir=`"$join`""
}
if ($Otlp) {
  $arguments += "--export-otlp-endpoint=$Otlp", "--export-otlp-cert-file=`"$(Join-Path $otlpDir 'tls.crt')`"",
    "--export-otlp-key-file=`"$(Join-Path $otlpDir 'tls.key')`"", "--join-state-dir=`"$join`""
  if ($Core) { $arguments += "--export-otlp-core=$Core" }
  if ($Ca) { $arguments += "--export-otlp-core-ca-fingerprint=$Ca" }
  if ($Token) { $arguments += "--export-otlp-token-file=`"$(Join-Path $otlpDir 'fleet.token')`"" }
  if ($Owner) { $arguments += "--export-otlp-owner=$Owner" }
  if ($Name) { $arguments += "--cluster-name=$Name" }
}
if ($Ui) { $arguments += "--ui-listen=$Ui" }

New-Service -Name $service -DisplayName 'Triage spot' -StartupType Automatic `
  -Description 'Watches this computer''s services and hardware for Triage.' `
  -BinaryPathName "`"$exe`" $($arguments -join ' ')" | Out-Null
& sc.exe failure $service reset= 86400 actions= restart/5000/restart/30000/restart/60000 | Out-Null
& sc.exe failureflag $service 1 | Out-Null
Start-Service -Name $service

Write-Host "triage-spot is installed and started. Log: $(Join-Path $data 'agent.log')"
if ($Ui) { Write-Host "Local page: http://$Ui" }
