param(
    [string]$InstallDir = (Join-Path $env:LOCALAPPDATA "WebNeon"),
    [switch]$Launch,
    [switch]$PortableOnly
)
$ErrorActionPreference = "Stop"
$root = Split-Path -Parent $PSScriptRoot
Push-Location $root
try {
    $InstallDir = [IO.Path]::GetFullPath($InstallDir)
    $binDir = Join-Path $InstallDir 'bin'
    $desktopExe = Join-Path $binDir 'wla-desktop.exe'
    $executables = @($desktopExe, (Join-Path $binDir 'wla.exe'))
    $checkIdle = {
        $running = Get-Process -Name 'wla-desktop','wla' -ErrorAction SilentlyContinue | Where-Object { $_.Path -in $executables }
        if ($running) { throw 'Installation in use. Check wla ps and wla jobs list --status running, then run wla quit when idle.' }
    }
    & $checkIdle
    $output = Join-Path $env:TEMP ('wla-install-' + [guid]::NewGuid().ToString('N'))
    try {
        & (Join-Path $PSScriptRoot 'build.ps1') -BuildZip -OutputRoot $output
        $archive = Join-Path $output 'dist\webneon-local-agent-windows-amd64.zip'
        $expected = (Get-Content -LiteralPath (Join-Path $output 'dist\SHA256SUMS.txt') -Raw).Split(' ')[0]
        if ((Get-FileHash -LiteralPath $archive).Hash -ne $expected) { throw 'Portable ZIP checksum mismatch' }
        $stage = Join-Path $output 'stage'
        Expand-Archive -LiteralPath $archive -DestinationPath $stage
        & $checkIdle
        New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null
        Get-ChildItem -LiteralPath $stage | Copy-Item -Destination $InstallDir -Recurse -Force
    } finally {
        if (Test-Path -LiteralPath $output) {
            Add-Type -AssemblyName Microsoft.VisualBasic
            [Microsoft.VisualBasic.FileIO.FileSystem]::DeleteDirectory($output, 'OnlyErrorDialogs', 'SendToRecycleBin')
        }
    }
    if ($PortableOnly) {
        Write-Host "Portable files installed at $InstallDir"
        return
    }

    # Ensure User PATH contains $InstallDir\bin
    $curPath = [Environment]::GetEnvironmentVariable("Path", "User")
    if (-not $curPath) { $curPath = "" }
    $entries = $curPath -split ";" | Where-Object { $_ -ne "" }
    if (-not ($entries | Where-Object { $_.Equals($binDir, [System.StringComparison]::OrdinalIgnoreCase) })) {
        $nextPath = if ($curPath.Trim()) { ($curPath.TrimEnd(";") + ";" + $binDir) } else { $binDir }
        [Environment]::SetEnvironmentVariable("Path", $nextPath, "User")
        Write-Host "Added to User PATH: $binDir" -ForegroundColor Green
    }

    # Create Desktop & Start Menu shortcuts pointing to wla-desktop.exe
    $iconPath = Join-Path $InstallDir "wla.ico"
    $iconLoc = if (Test-Path $iconPath) { "$iconPath,0" } else { "$desktopExe,0" }
    $wsh = New-Object -ComObject WScript.Shell
    $shortcutTargets = @(
        (Join-Path ([Environment]::GetFolderPath("Desktop")) "WebNeon.lnk"),
        (Join-Path ([Environment]::GetFolderPath("Programs")) "WebNeon.lnk")
    )
    foreach ($lnkPath in $shortcutTargets) {
        try {
            $sc = $wsh.CreateShortcut($lnkPath)
            $sc.TargetPath = $desktopExe
            $sc.Arguments = "--launch-state normal --mode windowed"
            $sc.WorkingDirectory = $binDir
            $sc.Description = "WebNeon Desktop Workbench"
            $sc.IconLocation = $iconLoc
            $sc.Save()
            Write-Host "Created shortcut: $lnkPath" -ForegroundColor Green
        } catch {
            Write-Warning "Failed to create shortcut ${lnkPath}: $_"
        }
    }

    # Notify Windows Explorer to refresh desktop & shortcut icon cache immediately
    try {
        Add-Type -Name ShellIconRefresh -Namespace WLAInstall -MemberDefinition '[DllImport("shell32.dll")] public static extern void SHChangeNotify(int wEventId, uint uFlags, IntPtr dwItem1, IntPtr dwItem2);' -ErrorAction SilentlyContinue
        [WLAInstall.ShellIconRefresh]::SHChangeNotify(0x08000000, 0x0000, [IntPtr]::Zero, [IntPtr]::Zero)
    } catch {}

    Write-Host "Installed WebNeon to $InstallDir" -ForegroundColor Green
    if ($Launch) {
        Start-Process -FilePath $desktopExe -ArgumentList "--launch-state", "normal", "--mode", "windowed" -WorkingDirectory $binDir
    }
} finally {
    Pop-Location
}
