# xyzzy 用 Claude 連携 (試作版) を xyzzy の site-lisp に入れる。
#   powershell -ExecutionPolicy Bypass -File install.ps1 [-XyzzyDir C:\path\to\xyzzy]
# claude-ide.l は UTF-8 で書いてあるので、xyzzy が確実に読める Shift_JIS に変換して置く。
param(
    [string]$XyzzyDir = (Join-Path $env:USERPROFILE 'Desktop\xyzzy')
)
$ErrorActionPreference = 'Stop'
$here = Split-Path -Parent $MyInvocation.MyCommand.Path

if (-not (Test-Path (Join-Path $XyzzyDir 'xyzzy.exe'))) {
    throw "xyzzy.exe が見つかりません: $XyzzyDir  (-XyzzyDir で指定してください)"
}
$exe = Join-Path $here 'bin\xyzzy-claude-bridge.exe'
if (-not (Test-Path $exe)) {
    throw "中継プログラムがありません。先に bridge フォルダで go build してください: $exe"
}

$siteLisp = Join-Path $XyzzyDir 'site-lisp'
$destDir = Join-Path $siteLisp 'claude-ide'
New-Item -ItemType Directory -Force $destDir | Out-Null

Copy-Item $exe $destDir -Force
$src = [IO.File]::ReadAllText((Join-Path $here 'lisp\claude-ide.l'), [Text.Encoding]::UTF8)
$src = $src -replace "`r?`n", "`r`n"
[IO.File]::WriteAllText((Join-Path $siteLisp 'claude-ide.l'), $src, [Text.Encoding]::GetEncoding(932))

Write-Host "インストールしました:"
Write-Host "  $(Join-Path $siteLisp 'claude-ide.l')"
Write-Host "  $(Join-Path $destDir 'xyzzy-claude-bridge.exe')"
Write-Host ""
Write-Host ".xyzzy に次の行を追加して xyzzy を再起動してください:"
Write-Host '  (require "claude-ide")'
