# Allow friends' connections to lodestar through the Windows firewall.
# Run once in an ADMIN PowerShell:  powershell -ExecutionPolicy Bypass -File scripts\open-firewall.ps1
$ErrorActionPreference = 'Stop'
$exe = (Resolve-Path (Join-Path $PSScriptRoot '..\lodestar.exe')).Path
Get-NetFirewallRule -DisplayName 'lodestar*' -ErrorAction SilentlyContinue | Remove-NetFirewallRule
# Friends tab (WebRTC): one UDP port for every player (serve -ice-udp-port, default 19210)
New-NetFirewallRule -DisplayName 'lodestar friends tab (UDP 19210)' -Direction Inbound -Program $exe -Protocol UDP -LocalPort 19210 -Action Allow -Profile Any | Out-Null
# LAN join (serve -lan, default 19172), private networks only
New-NetFirewallRule -DisplayName 'lodestar LAN (UDP 19172)' -Direction Inbound -Program $exe -Protocol UDP -LocalPort 19172 -Action Allow -Profile Private | Out-Null
Write-Host "firewall rules added for $exe"
