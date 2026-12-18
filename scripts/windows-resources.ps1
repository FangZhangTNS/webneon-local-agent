$ErrorActionPreference = 'Stop'
Push-Location (Split-Path -Parent $PSScriptRoot)
try {
    $version = (Get-Content extension/manifest.json -Raw | ConvertFrom-Json).version
    if ($version -notmatch '^\d+\.\d+\.\d+$') { throw 'Expected a three-part version' }
    $numbers = $version.Replace('.', ',') + ',0'
    foreach ($name in 'wla','wla-desktop') {
        $label = if ($name -eq 'wla') { 'WebNeon CLI' } else { 'WebNeon Desktop' }
        $rc = Join-Path $env:TEMP ("webneon-" + [guid]::NewGuid().ToString('N') + '.rc')
        @"
1 ICON "assets/wla.ico"
1 VERSIONINFO
FILEVERSION $numbers
PRODUCTVERSION $numbers
FILEOS 0x40004
FILETYPE 1
BEGIN
  BLOCK "StringFileInfo"
  BEGIN
    BLOCK "040904b0"
    BEGIN
      VALUE "ProductName", "WebNeon\0"
      VALUE "FileDescription", "$label\0"
      VALUE "FileVersion", "$version\0"
      VALUE "ProductVersion", "$version\0"
      VALUE "OriginalFilename", "$name.exe\0"
    END
  END
  BLOCK "VarFileInfo"
  BEGIN
    VALUE "Translation", 0x409, 1200
  END
END
"@ | Set-Content -LiteralPath $rc -Encoding ascii
        try {
            windres --target=pe-x86-64 -I . -i $rc -O coff -o "cmd/$name/rsrc_windows_amd64.syso"
            if ($LASTEXITCODE) { throw "windres failed for $name" }
        } finally {
            Add-Type -AssemblyName Microsoft.VisualBasic
            [Microsoft.VisualBasic.FileIO.FileSystem]::DeleteFile($rc, 'OnlyErrorDialogs', 'SendToRecycleBin')
        }
    }
} finally { Pop-Location }
