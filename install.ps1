# Installs the latest berth release on Windows:
#   irm https://raw.githubusercontent.com/ZeoXer/berth/main/install.ps1 | iex
# Puts berth.exe, berth-mcp.exe and zbpack-json.exe in %LOCALAPPDATA%\berth
# (or $env:BERTH_INSTALL_DIR) and adds that folder to the user's PATH.
# Later updates: berth update
$ErrorActionPreference = 'Stop'
$repo = 'ZeoXer/berth'
$dir = if ($env:BERTH_INSTALL_DIR) { $env:BERTH_INSTALL_DIR } else { Join-Path $env:LOCALAPPDATA 'berth' }

$rel = Invoke-RestMethod "https://api.github.com/repos/$repo/releases/latest"
$asset = $rel.assets | Where-Object { $_.name -like '*-windows-amd64.zip' } | Select-Object -First 1
if (-not $asset) { throw "release $($rel.tag_name) has no Windows package" }

$tmp = Join-Path ([IO.Path]::GetTempPath()) ("berth-" + [guid]::NewGuid())
New-Item -ItemType Directory $tmp | Out-Null
try {
    $zip = Join-Path $tmp $asset.name
    Write-Host "downloading $($asset.name)"
    Invoke-WebRequest $asset.browser_download_url -OutFile $zip -UseBasicParsing
    Expand-Archive $zip -DestinationPath $tmp
    $src = (Get-ChildItem $tmp -Directory | Select-Object -First 1).FullName
    New-Item -ItemType Directory -Force $dir | Out-Null
    foreach ($f in 'berth.exe', 'berth-mcp.exe', 'zbpack-json.exe') {
        $dst = Join-Path $dir $f
        Remove-Item "$dst.old" -Force -ErrorAction SilentlyContinue
        # A running .exe cannot be overwritten but can be renamed.
        if (Test-Path $dst) { Move-Item -Force $dst "$dst.old" }
        Copy-Item (Join-Path $src $f) $dst
    }
} finally {
    Remove-Item -Recurse -Force $tmp -ErrorAction SilentlyContinue
}

$userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
if (($userPath -split ';') -notcontains $dir) {
    [Environment]::SetEnvironmentVariable('Path', ($userPath.TrimEnd(';') + ';' + $dir), 'User')
    Write-Host "added $dir to PATH (open a new terminal to use it)"
}
Write-Host "installed berth $($rel.tag_name) in $dir"
& (Join-Path $dir 'berth-mcp.exe') -check
