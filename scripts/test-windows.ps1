param()
$ErrorActionPreference = "Stop"
$Root = Split-Path -Parent $PSScriptRoot
Push-Location $Root
$tmp = $null
$oldConfig = $env:MOTE_CONFIG_DIR
try {
    if (-not (Get-Command go -ErrorAction SilentlyContinue)) {
        throw "go was not found in PATH"
    }
    $tmp = Join-Path ([System.IO.Path]::GetTempPath()) ("mote-smoke-" + [guid]::NewGuid().ToString("N"))
    New-Item -ItemType Directory -Path $tmp | Out-Null
    $exe = Join-Path $tmp "mote.exe"
    & go build -o $exe ./cmd/mote
    if ($LASTEXITCODE -ne 0) { throw "go build failed" }

    $env:MOTE_CONFIG_DIR = Join-Path $tmp "config"
    New-Item -ItemType Directory -Path $env:MOTE_CONFIG_DIR | Out-Null

    function Run-Mote {
        param([string[]]$Arguments)
        $out = & $exe @Arguments 2>&1
        if ($LASTEXITCODE -ne 0) {
            throw "mote $($Arguments -join ' ') failed with exit $LASTEXITCODE`n$out"
        }
        return ($out | Out-String)
    }

    $version = Run-Mote -Arguments @("--version")
    if ($version -notmatch "mote") { throw "version output missing: $version" }
    $help = Run-Mote -Arguments @("--help")
    foreach ($needle in @("-p", "--print", "--json", "--image", "auto | yolo (plan is read-only)")) {
        if ($help -notmatch [regex]::Escape($needle)) { throw "help missing $needle" }
    }
    $runHelp = Run-Mote -Arguments @("run", "--help")
    if ($runHelp -notmatch "Usage:") { throw "run help missing usage" }
    $doctor = & $exe doctor --json 2>$null | Out-String
    if ($LASTEXITCODE -ne 0) { throw "doctor --json failed with exit $LASTEXITCODE" }
    try { $null = $doctor | ConvertFrom-Json } catch { throw "doctor --json is not valid JSON: $doctor" }

    $cmdOut = & cmd.exe /d /c "`"$exe`" --version" 2>&1
    if ($LASTEXITCODE -ne 0 -or (($cmdOut | Out-String) -notmatch "mote")) {
        throw "CMD launch failed: $cmdOut"
    }

    $stdoutFile = Join-Path $tmp "stdout.txt"
    $stderrFile = Join-Path $tmp "stderr.txt"
    $proc = Start-Process -FilePath $exe -ArgumentList @("--prompt", "hello") -Wait -PassThru -NoNewWindow -RedirectStandardOutput $stdoutFile -RedirectStandardError $stderrFile
    if ($proc.ExitCode -ne 2) {
        throw "--prompt should be rejected with exit 2, got $($proc.ExitCode)"
    }
    $err = Get-Content -Raw -ErrorAction SilentlyContinue $stderrFile
    if ($err -notmatch "not supported") { throw "--prompt error missing: $err" }

    Write-Host "Windows CLI/CMD smoke tests passed"
}
finally {
    if ($null -eq $oldConfig) { Remove-Item Env:MOTE_CONFIG_DIR -ErrorAction SilentlyContinue } else { $env:MOTE_CONFIG_DIR = $oldConfig }
    if ($tmp -and (Test-Path $tmp)) { Remove-Item -Recurse -Force $tmp }
    Pop-Location
}
