# StealthScale one-liner installer (Windows PowerShell)
#
# Installs both `stealthscale.exe` and `stscale.exe` into your user folder
# (no Administrator required), adds it to your PATH, displays your current
# system state, and opens the friendly interactive dashboard.
#
# Quick install (one-liner in PowerShell):
#   irm https://raw.githubusercontent.com/TomiWebPro/stealthscale/main/scripts/install.ps1 | iex
#
# Customize via environment variables when piping to iex (or parameters directly):
#   $env:STEALTHSCALE_MODE = "join"      # "join", "server", or "" (dashboard)
#   $env:STEALTHSCALE_NO_LAUNCH = "1"    # skip launching interactive dashboard
#   $env:STEALTHSCALE_INSTALL_DIR = "..."
#   $env:STEALTHSCALE_RELEASE_URL = "..."
#   $env:STEALTHSCALE_VERSION = "v0.1.0"
#   $env:STEALTHSCALE_REF = "main"

param(
    [string]$BinaryPath = "",
    [string]$ReleaseUrl = $(if ($env:STEALTHSCALE_RELEASE_URL) { $env:STEALTHSCALE_RELEASE_URL } else { "" }),
    [string]$Version = $(if ($env:STEALTHSCALE_VERSION) { $env:STEALTHSCALE_VERSION } else { "" }),
    [string]$Ref = $(if ($env:STEALTHSCALE_REF) { $env:STEALTHSCALE_REF } else { "main" }),
    [string]$InstallDir = $(if ($env:STEALTHSCALE_INSTALL_DIR) { $env:STEALTHSCALE_INSTALL_DIR } else { "" }),
    [string]$Mode = $(if ($env:STEALTHSCALE_MODE) { $env:STEALTHSCALE_MODE } else { "" }),
    [switch]$Join,
    [switch]$NoLaunch
)

$ErrorActionPreference = "Stop"
$Repo = "TomiWebPro/stealthscale"
$RepoUrl = "https://github.com/$Repo.git"

if ($Join) { $Mode = "join" }
if ($env:STEALTHSCALE_NO_LAUNCH -eq "1") { $NoLaunch = $true }

try {
    [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12 -bor [Net.SecurityProtocolType]::Tls13
} catch {
    [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12
}

Write-Host ""
Write-Host "============================================" -ForegroundColor Cyan
Write-Host "  Welcome to StealthScale Setup" -ForegroundColor Cyan
Write-Host "============================================" -ForegroundColor Cyan
Write-Host ""

$archRaw = $env:PROCESSOR_ARCHITECTURE
switch ($archRaw.ToUpper()) {
    "AMD64" { $arch = "amd64" }
    "ARM64" { $arch = "arm64" }
    default { $arch = $archRaw.ToLower() }
}
Write-Host "[*] Detected system: windows/$arch"

if (-not $InstallDir) {
    $localApp = $env:LOCALAPPDATA
    if (-not $localApp) { $localApp = Join-Path $env:USERPROFILE "AppData\Local" }
    $InstallDir = Join-Path $localApp "Programs\StealthScale"
}
New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null

$binPrimary = Join-Path $InstallDir "stealthscale.exe"
$binAlias = Join-Path $InstallDir "stscale.exe"
$tmpDir = Join-Path ([System.IO.Path]::GetTempPath()) ("stealthscale-install-" + [guid]::NewGuid().ToString("N"))
New-Item -ItemType Directory -Path $tmpDir -Force | Out-Null

function Try-DownloadRelease {
    param([string]$OutFile)
    $headers = @{ "User-Agent" = "StealthScale-Installer" }
    $release = $null
    if ($Version) {
        try {
            $release = Invoke-RestMethod -Uri "https://api.github.com/repos/$Repo/releases/tags/$Version" -Headers $headers -UseBasicParsing
        } catch {
            return $false
        }
    } else {
        try {
            $release = Invoke-RestMethod -Uri "https://api.github.com/repos/$Repo/releases/latest" -Headers $headers -UseBasicParsing
        } catch {
            # Fall back to newest published release (includes prereleases like alpha)
            try {
                $list = Invoke-RestMethod -Uri "https://api.github.com/repos/$Repo/releases?per_page=5" -Headers $headers -UseBasicParsing
                $release = $list | Where-Object { -not $_.draft -and $_.assets.Count -gt 0 } | Select-Object -First 1
            } catch {
                return $false
            }
        }
    }
    if (-not $release -or -not $release.assets) {
        return $false
    }

    $pattern = "_windows_$arch\.exe$"
    $asset = $release.assets | Where-Object { $_.name -match $pattern } | Select-Object -First 1
    if (-not $asset) {
        return $false
    }

    Write-Host "[*] Downloading release binary $($asset.name)..."
    Invoke-WebRequest -Uri $asset.browser_download_url -OutFile $OutFile -UseBasicParsing

    $checksumAsset = $release.assets | Where-Object { $_.name -eq "checksums.txt" } | Select-Object -First 1
    if ($checksumAsset) {
        $checksumPath = Join-Path $tmpDir "checksums.txt"
        try {
            Invoke-WebRequest -Uri $checksumAsset.browser_download_url -OutFile $checksumPath -UseBasicParsing
            $lines = Get-Content $checksumPath
            $match = $lines | Where-Object { $_ -match ("\s+" + [regex]::Escape($asset.name) + "$") } | Select-Object -First 1
            if ($match) {
                $expected = ($match -split "\s+")[0].ToLower()
                $actual = (Get-FileHash -Path $OutFile -Algorithm SHA256).Hash.ToLower()
                if ($actual -ne $expected) {
                    throw "Checksum mismatch for $($asset.name) (expected $expected, got $actual)"
                }
                Write-Host "[*] Verified SHA-256 checksum."
            }
        } catch {
            if ($_.Exception.Message -like "Checksum mismatch*") { throw }
        }
    }
    return $true
}

try {
    $builtBin = Join-Path $tmpDir "stealthscale.exe"
    $readyBin = ""

    if ($BinaryPath) {
        if (-not (Test-Path $BinaryPath)) {
            throw "Binary not found at $BinaryPath"
        }
        Write-Host "[*] Installing binary from $BinaryPath..."
        $readyBin = $BinaryPath
    } elseif ($ReleaseUrl) {
        Write-Host "[*] Downloading StealthScale from $ReleaseUrl..."
        Invoke-WebRequest -Uri $ReleaseUrl -OutFile $builtBin -UseBasicParsing
        $readyBin = $builtBin
    } elseif ((Test-Path ".\go.mod") -and (Get-Command go -ErrorAction SilentlyContinue)) {
        Write-Host "[*] Building StealthScale from this folder (uses Go build cache)..."
        & go build -o $builtBin ./cmd/stealthscale
        if ($LASTEXITCODE -ne 0) { throw "go build failed" }
        $readyBin = $builtBin
    } elseif (Test-Path ".\stealthscale.exe") {
        Write-Host "[*] Found local .\stealthscale.exe — installing..."
        $readyBin = ".\stealthscale.exe"
    } elseif (Test-Path ".\stscale.exe") {
        Write-Host "[*] Found local .\stscale.exe — installing..."
        $readyBin = ".\stscale.exe"
    } elseif (Try-DownloadRelease -OutFile $builtBin) {
        $readyBin = $builtBin
    } elseif ((Get-Command go -ErrorAction SilentlyContinue) -and (Get-Command git -ErrorAction SilentlyContinue)) {
        Write-Host "[*] No prebuilt release found yet — building from source ($Ref)..."
        Write-Host "    This usually takes 1-2 minutes the first time."
        $srcDir = Join-Path $tmpDir "src"
        & git clone --depth 1 --branch $Ref $RepoUrl $srcDir
        if ($LASTEXITCODE -ne 0) { throw "git clone failed" }
        Push-Location $srcDir
        try {
            & go build -o $builtBin ./cmd/stealthscale
            if ($LASTEXITCODE -ne 0) { throw "go build failed" }
        } finally {
            Pop-Location
        }
        $readyBin = $builtBin
    } else {
        Write-Host ""
        Write-Host "[!] Could not install StealthScale automatically." -ForegroundColor Red
        Write-Host "    No prebuilt release was found for windows/$arch, and Go/git are not installed."
        Write-Host ""
        Write-Host "    Options:"
        Write-Host "      1) Install Go 1.26+ and Git, then re-run this installer"
        Write-Host "      2) Download a release binary and pass -BinaryPath .\stealthscale.exe"
        exit 1
    }

    Copy-Item -Path $readyBin -Destination $binPrimary -Force
    Copy-Item -Path $readyBin -Destination $binAlias -Force
    Write-Host "[*] Installed: $binPrimary (plus short alias: stscale.exe)" -ForegroundColor Green

    # Add install folder to User PATH if missing
    $userPath = [Environment]::GetEnvironmentVariable("Path", "User")
    $pathEntries = @()
    if ($userPath) { $pathEntries = $userPath -split ";" | Where-Object { $_ -ne "" } }
    if ($pathEntries -notcontains $InstallDir) {
        $newUserPath = (@($InstallDir) + $pathEntries) -join ";"
        [Environment]::SetEnvironmentVariable("Path", $newUserPath, "User")
        Write-Host "[*] Added $InstallDir to your User PATH (new terminals will pick it up automatically)."
    }
    if (($env:Path -split ";") -notcontains $InstallDir) {
        $env:Path = "$InstallDir;$env:Path"
    }

    Write-Host ""
    Write-Host "============================================" -ForegroundColor Cyan
    Write-Host "  Current System State" -ForegroundColor Cyan
    Write-Host "============================================" -ForegroundColor Cyan
    Write-Host ""
    try {
        & $binPrimary peers
    } catch {
        Write-Host "[!] Run 'stealthscale peers' to check status."
    }

    Write-Host ""
    Write-Host "============================================" -ForegroundColor Green
    Write-Host "  All Set!" -ForegroundColor Green
    Write-Host "============================================" -ForegroundColor Green
    Write-Host ""
    Write-Host "  Anytime you want the interactive menu or status, just run:"
    Write-Host "    stealthscale"
    Write-Host ""
    Write-Host "  Useful shortcuts:"
    Write-Host "    stealthscale join      Join a network with a Magic String"
    Write-Host "    stealthscale peers     See devices & how to connect"
    Write-Host "    stealthscale invite    Create a Magic String for someone else"
    Write-Host ""

    if ($Mode -eq "server") {
        Write-Host "  Server quick start:"
        Write-Host "    1) Start server:  stealthscale serve"
        Write-Host "    2) Open WebUI:    http://127.0.0.1:8080/web"
        Write-Host "    3) Windows service (optional): packaging\windows\install.ps1"
        Write-Host ""
        exit 0
    }

    if (-not $NoLaunch -and [Environment]::UserInteractive) {
        if ($Mode -eq "join") {
            & $binPrimary join
        } else {
            $answer = Read-Host "Open the interactive dashboard now? [Y/n]"
            if (-not $answer -or $answer -match "^[yY]") {
                & $binPrimary
            }
        }
    }
} finally {
    if (Test-Path $tmpDir) {
        Remove-Item -Path $tmpDir -Recurse -Force -ErrorAction SilentlyContinue
    }
}
