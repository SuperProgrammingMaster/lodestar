# Installs Bedrock Dedicated Server into lodestar\bds and writes this project's server.properties.
#
#   powershell -File scripts\setup-bds.ps1 -Source "D:\some\bedrock-server"   # copy an unpacked BDS install
#   powershell -File scripts\setup-bds.ps1 -Zip "C:\Downloads\bedrock-server-1.26.70.3.zip"
#   powershell -File scripts\setup-bds.ps1                                     # only rewrite server.properties
#
# The copy skips everything that belongs to the other server (its worlds, permissions, allowlist, script configs,
# development packs), so the result does not depend on where it came from. Run it with BDS stopped.
# The BDS version must match the gateway's protocol (internal/gateway DefaultVersion, gophertunnel's protocol).
param(
    [string]$Source = "",
    [string]$Zip = "",
    [switch]$Force
)
$ErrorActionPreference = "Stop"
$root = Split-Path -Parent $PSScriptRoot
$bds = Join-Path $root "bds"

if ($Zip -ne "") {
    $tmp = Join-Path $env:TEMP ("agentcraft_bds_" + [guid]::NewGuid().ToString("N"))
    Expand-Archive -Path $Zip -DestinationPath $tmp
    $Source = $tmp
}

if ($Source -ne "") {
    if (-not (Test-Path (Join-Path $Source "bedrock_server.exe"))) { throw "no bedrock_server.exe in $Source" }
    if ((Test-Path (Join-Path $bds "bedrock_server.exe")) -and -not $Force) {
        throw "bds\ already has a server; pass -Force to overwrite its program files (worlds are kept)"
    }
    New-Item -ItemType Directory -Force $bds | Out-Null
    # /E all folders, /XD skip folders, /XF skip files. Exit codes below 8 are success for robocopy.
    robocopy $Source $bds /E /NFL /NDL /NJH /NJS /NP `
        /XD worlds development_behavior_packs development_resource_packs development_skin_packs world_templates `
        /XF server.properties permissions.json allowlist.json packet-statistics.txt *.log | Out-Null
    if ($LASTEXITCODE -ge 8) { throw "robocopy failed ($LASTEXITCODE)" }
    # script configs of the other server's packs: keep only the default one
    Get-ChildItem (Join-Path $bds "config") -Directory -ErrorAction SilentlyContinue | Where-Object { $_.Name -ne "default" } | Remove-Item -Recurse -Force
    foreach ($d in "worlds", "development_behavior_packs", "development_resource_packs", "development_skin_packs", "world_templates") {
        New-Item -ItemType Directory -Force (Join-Path $bds $d) | Out-Null
    }
    $tmpl = Join-Path $Source "server.properties.orig"
    if (-not (Test-Path $tmpl)) { $tmpl = Join-Path $Source "server.properties" }
    Copy-Item $tmpl (Join-Path $bds "server.properties.orig") -Force
    Set-Content -Path (Join-Path $bds "permissions.json") -Value "[]" -Encoding ascii
    Set-Content -Path (Join-Path $bds "allowlist.json") -Value "[]" -Encoding ascii
    if ($Zip -ne "") { Remove-Item -Recurse -Force $Source }
    Write-Host "BDS copied to $bds"
}

if (-not (Test-Path (Join-Path $bds "bedrock_server.exe"))) { throw "bds\bedrock_server.exe is missing: run with -Source or -Zip first" }

# server.properties = the vanilla template with this project's values (server\server.properties.json).
$template = Join-Path $bds "server.properties.orig"
if (-not (Test-Path $template)) { throw "bds\server.properties.orig (the vanilla template) is missing" }
$overrides = Get-Content (Join-Path $root "server\server.properties.json") -Raw -Encoding UTF8 | ConvertFrom-Json
$seen = @{}
$out = foreach ($line in [IO.File]::ReadAllLines($template)) {
    if ($line -match '^\s*([a-z0-9\-]+)=(.*)$') {
        $key = $Matches[1]
        $prop = $overrides.PSObject.Properties[$key]
        if ($null -ne $prop) { $seen[$key] = $true; "$key=$($prop.Value)"; continue }
    }
    $line
}
$extra = foreach ($p in $overrides.PSObject.Properties) { if (-not $seen[$p.Name]) { "$($p.Name)=$($p.Value)" } }
$all = @($out) + @($extra)
[IO.File]::WriteAllLines((Join-Path $bds "server.properties"), [string[]]$all, (New-Object System.Text.UTF8Encoding($false)))
$ver = (Get-Item (Join-Path $bds "bedrock_server.exe")).VersionInfo.ProductVersion
Write-Host "server.properties written (BDS $ver)"
