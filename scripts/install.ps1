# Installe devzonectl (autonome) sur Windows depuis la dernière release, somme SHA-256 vérifiée.
#   irm https://raw.githubusercontent.com/SimBienvenueHoulBoumi/devzone-agent/main/scripts/install.ps1 | iex
# Variables : DEVZONECTL_VERSION (vX.Y.Z, défaut : dernière release), DEVZONECTL_BIN (dossier),
# DEVZONECTL_BASE_URL (miroir des archives, prioritaire sur la version).
$ErrorActionPreference = 'Stop'

$repo = 'SimBienvenueHoulBoumi/devzone-agent'
$bindir = if ($env:DEVZONECTL_BIN) { $env:DEVZONECTL_BIN } else { Join-Path $env:LOCALAPPDATA 'devzone\bin' }
$arch = switch ($env:PROCESSOR_ARCHITECTURE) {
  'AMD64' { 'amd64' }
  'ARM64' { 'arm64' }
  default { throw "devzonectl: unsupported architecture $env:PROCESSOR_ARCHITECTURE" }
}
$base = if ($env:DEVZONECTL_BASE_URL) {
  $env:DEVZONECTL_BASE_URL
} elseif ($env:DEVZONECTL_VERSION) {
  "https://github.com/$repo/releases/download/$env:DEVZONECTL_VERSION"
} else {
  "https://github.com/$repo/releases/latest/download"
}
$archive = "devzonectl_windows_$arch.zip"
$tmp = Join-Path ([System.IO.Path]::GetTempPath()) ([System.Guid]::NewGuid())
New-Item -ItemType Directory -Path $tmp | Out-Null
try {
  Invoke-WebRequest -UseBasicParsing -Uri "$base/$archive" -OutFile (Join-Path $tmp $archive)
  Invoke-WebRequest -UseBasicParsing -Uri "$base/SHA256SUMS" -OutFile (Join-Path $tmp 'SHA256SUMS')
  $line = Get-Content (Join-Path $tmp 'SHA256SUMS') | Where-Object { ($_ -split '\s+')[1] -eq $archive }
  $expected = if ($line) { ($line -split '\s+')[0] } else { '' }
  $actual = (Get-FileHash -Algorithm SHA256 (Join-Path $tmp $archive)).Hash.ToLowerInvariant()
  if (-not $expected -or $expected -ne $actual) {
    throw "devzonectl: checksum mismatch for $archive, nothing installed"
  }
  Expand-Archive -Path (Join-Path $tmp $archive) -DestinationPath $tmp -Force
  New-Item -ItemType Directory -Force -Path $bindir | Out-Null
  Copy-Item -Force (Join-Path $tmp 'devzonectl.exe') (Join-Path $bindir 'devzonectl.exe')
  $userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
  if (-not (($userPath -split ';') -contains $bindir)) {
    [Environment]::SetEnvironmentVariable('Path', "$userPath;$bindir", 'User')
    $env:Path = "$env:Path;$bindir"
    Write-Output "$bindir added to your user PATH (open a new terminal elsewhere)"
  }
  $version = & (Join-Path $bindir 'devzonectl.exe') version
  Write-Output "devzonectl $version installed in $bindir"
} finally {
  Remove-Item -Recurse -Force $tmp
}
