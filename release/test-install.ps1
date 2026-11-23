# Tests install.ps1 against a fake release served from a local HttpListener.
# Needs Go (for the stub binary) and an OpenSSL 3 (Git for Windows). Signs
# with a throwaway key; install.ps1's key block is rewritten in a copy only.
# Runs the cases under the PowerShell host that runs this script, so the
# workflow runs it once with powershell.exe (5.1) and once with pwsh (7).
# The cases need Windows (drive paths, the user PATH, .exe); -SelfTest also
# runs elsewhere when Go and OpenSSL 3 are installed.
#   release\test-install.ps1            all cases
#   release\test-install.ps1 -SelfTest  fixture builder, server and runner checks only
# Dot-sourcing (. release\test-install.ps1) loads the functions without running.
param([switch]$SelfTest)
Set-StrictMode -Version 2.0
$ErrorActionPreference = 'Stop'
$Here = Split-Path -Parent $MyInvocation.MyCommand.Path
$RepoRoot = (Resolve-Path (Join-Path $Here '..')).Path
$Work = Join-Path ([IO.Path]::GetTempPath()) ('agentmesh-itest-' + [guid]::NewGuid().ToString('N'))
$Fx = Join-Path $Work 'fixture'
$Port = Get-Random -Minimum 20000 -Maximum 40000
$Base = "http://127.0.0.1:$Port"
$Server = $null
$OpenSsl = $null
$HostExe = (Get-Process -Id $PID).Path
$IsWin = [Environment]::OSVersion.Platform -eq [PlatformID]::Win32NT
$Hidden = if ($IsWin) { @{ WindowStyle = 'Hidden' } } else { @{} }

# Get-RawUserPath reads the user Path value from the registry as stored (%VAR%
# entries unexpanded) with its value kind, so Cleanup puts back exactly what
# was there. Outside Windows there is no registry: Value is null.
function Get-RawUserPath {
    if (-not $IsWin) { return @{ Value = $null; Kind = $null } }
    $k = [Microsoft.Win32.Registry]::CurrentUser.CreateSubKey('Environment')
    try {
        $v = $k.GetValue('Path', $null, [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
        if ($null -eq $v) { return @{ Value = $null; Kind = $null } }
        return @{ Value = [string]$v; Kind = $k.GetValueKind('Path') }
    } finally { $k.Close() }
}

function Set-RawUserPath([hashtable]$Saved) {
    if (-not $IsWin) { return }
    $k = [Microsoft.Win32.Registry]::CurrentUser.CreateSubKey('Environment')
    try {
        if ($null -eq $Saved.Value) { $k.DeleteValue('Path', $false) }
        else { $k.SetValue('Path', $Saved.Value, $Saved.Kind) }
    } finally { $k.Close() }
    # Let running programs see the change, as setting a user variable does.
    try { [Environment]::SetEnvironmentVariable('AGENTMESH_PATH_REFRESH', $null, 'User') } catch { }
}

$SavedUserPath = Get-RawUserPath
$script:Pass = 0; $script:Fail = 0

function Find-OpenSsl3 {
    foreach ($c in @('openssl', "$env:ProgramFiles\Git\usr\bin\openssl.exe", "$env:ProgramFiles\Git\mingw64\bin\openssl.exe", "$env:ProgramFiles\Git\clangarm64\bin\openssl.exe")) {
        $cmd = Get-Command $c -ErrorAction SilentlyContinue
        if ($cmd -and ((& $cmd.Source version | Select-Object -First 1) -match '^OpenSSL ([3-9]|[1-9][0-9]+)\.')) { return $cmd.Source }
    }
    throw 'test-install.ps1: no OpenSSL 3 or newer found (install Git for Windows)'
}

function Get-OpenSsl3 {
    if (-not $script:OpenSsl) { $script:OpenSsl = Find-OpenSsl3 }
    return $script:OpenSsl
}

# Invoke-Ssl runs OpenSSL and throws on a non-zero exit. stderr is merged and
# discarded under a relaxed ErrorActionPreference: with 'Stop', Windows
# PowerShell 5.1 turns a redirected stderr line into a terminating
# NativeCommandError.
function Invoke-Ssl([string[]]$SslArgs) {
    $ssl = Get-OpenSsl3
    $eap = $ErrorActionPreference; $ErrorActionPreference = 'Continue'
    $global:LASTEXITCODE = 1
    try { & $ssl @SslArgs 2>&1 | Out-Null; $code = $LASTEXITCODE } finally { $ErrorActionPreference = $eap }
    if ($code -ne 0) { throw "test-install.ps1: openssl $($SslArgs[0]) failed with exit code $code" }
}

# Cleanup runs on every exit path (success, failure, Ctrl-C) and twice is fine.
function Cleanup {
    $cur = Get-RawUserPath
    if ($cur.Value -ne $SavedUserPath.Value -or $cur.Kind -ne $SavedUserPath.Kind) { Set-RawUserPath $SavedUserPath }
    if ($script:Server) {
        Stop-Process -Id $script:Server.Id -Force -ErrorAction SilentlyContinue
        $null = $script:Server.WaitForExit(3000)
        $script:Server = $null
    }
    # Only stubs started from this run's work directory: never the user's real agentmesh sessions (the VM runs them).
    Get-Process -Name agentmesh, agentmesh-mcponly -ErrorAction SilentlyContinue | Where-Object { $p = $_.Path; $p -and ($p -like "$Work*") } | Stop-Process -Force -ErrorAction SilentlyContinue
    foreach ($i in 1..5) {
        if (-not (Test-Path -LiteralPath $Work)) { break }
        Remove-Item -LiteralPath $Work -Recurse -Force -ErrorAction SilentlyContinue
        if (Test-Path -LiteralPath $Work) { Start-Sleep -Milliseconds 300 }
    }
}

# Set-EnvMap sets process environment variables from the map (a null or empty
# value removes the variable) and returns what was there, for Restore-EnvMap.
function Set-EnvMap([hashtable]$Map) {
    $saved = @{}
    foreach ($k in $Map.Keys) {
        $saved[$k] = [Environment]::GetEnvironmentVariable($k)
        $v = $Map[$k]
        if ($v -is [string] -and $v -eq '') { $v = $null }
        # PowerShell turns $null into "" for a .NET string parameter, which sets an empty variable on Unix; [NullString] passes a real null.
        if ($null -eq $v) { $v = [NullString]::Value }
        [Environment]::SetEnvironmentVariable($k, $v)
    }
    return $saved
}

function Restore-EnvMap([hashtable]$Saved) {
    foreach ($k in $Saved.Keys) { $v = $Saved[$k]; if ($null -eq $v) { $v = [NullString]::Value }; [Environment]::SetEnvironmentVariable($k, $v) }
}

# Quote-Arg quotes one argument for Start-Process -ArgumentList, which joins
# its list with spaces and does no quoting of its own.
function Quote-Arg([string]$A) { return '"' + $A + '"' }

# Set-KeyBlock rewrites the $PubKeyPem here-string between the markers (the
# PowerShell twin of release/embed-key.sh).
function Set-KeyBlock([string]$Script, [string]$Pem) {
    $text = Get-Content -LiteralPath $Script -Raw
    $pattern = '(?s)(# BEGIN agentmesh release public key\r?\n).*?(# END agentmesh release public key)'
    if (-not [regex]::IsMatch($text, $pattern)) { throw "test-install.ps1: no key block markers in $Script" }
    $block = "`$PubKeyPem = @'`n" + $Pem.Trim() + "`n'@`n"
    $new = [regex]::Replace($text, $pattern, { param($m) $m.Groups[1].Value + $block + $m.Groups[2].Value })
    [IO.File]::WriteAllText($Script, $new)
}

function Add-Byte([string]$Path) { $s = [IO.File]::Open($Path, 'Append'); try { $s.WriteByte(0) } finally { $s.Close() } }

# Write-Sums writes SHA256SUMS for the four zips (agentmesh and
# agentmesh-mcponly, per architecture) and install.ps1 in a release directory and signs it with the throwaway key.
function Write-Sums([string]$Dir, [string]$Tag) {
    $sums = foreach ($f in "agentmesh-$Tag-windows-amd64.zip", "agentmesh-$Tag-windows-arm64.zip", "agentmesh-mcponly-$Tag-windows-amd64.zip", "agentmesh-mcponly-$Tag-windows-arm64.zip", 'install.ps1') {
        (Get-FileHash -Algorithm SHA256 -LiteralPath (Join-Path $Dir $f)).Hash.ToLower() + '  ' + $f
    }
    [IO.File]::WriteAllText((Join-Path $Dir 'SHA256SUMS'), ($sums -join "`n") + "`n")
    Invoke-Ssl @('pkeyutl', '-sign', '-rawin', '-inkey', (Join-Path $Work 'key.pem'), '-in', (Join-Path $Dir 'SHA256SUMS'), '-out', (Join-Path $Dir 'SHA256SUMS.sig'))
}

# New-Stub builds the stub agentmesh.exe (or another stub, for a fake OpenSSL
# or git) reporting $Version.
function New-Stub([string]$Version, [string]$Out) {
    $savedCgo = Set-EnvMap @{ 'CGO_ENABLED' = '0' }
    Push-Location (Join-Path (Join-Path $Here 'testdata') 'stub')
    try {
        & go build -trimpath -ldflags "-s -w -X 'main.version=$Version'" -o $Out .
        if ($LASTEXITCODE -ne 0) { throw 'stub build failed' }
    } finally { Pop-Location; Restore-EnvMap $savedCgo }
}

# Get-HostArch is the architecture of this machine as the release assets name
# it, read independently of install.ps1's Get-Arch (which reads the registry)
# so a wrong choice there is caught.
function Get-HostArch {
    if ($IsWin) { $a = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE } }
    else { $a = (& uname -m) }
    switch -Regex ("$a".ToLower()) {
        '^(amd64|x86_64)$' { return 'amd64' }
        '^(arm64|aarch64)$' { return 'arm64' }
        default { throw "test-install.ps1: unsupported host architecture '$a'" }
    }
}

# New-Release writes one release directory: the zips of agentmesh and of
# agentmesh-mcponly per architecture. The zip for this machine's architecture
# holds a stub reporting $Version; the other zip's stub reports
# WRONGARCH-$Version, so installing the wrong asset fails every case that
# checks the version.
function New-Release([string]$Variant, [string]$Tag, [string]$Version) {
    $d = Join-Path $Fx (Join-Path $Variant $Tag)
    New-Item -ItemType Directory -Force -Path $d | Out-Null
    $hostArch = Get-HostArch
    foreach ($a in 'amd64', 'arm64') {
        $bin = Join-Path $d "bin-$a"
        New-Item -ItemType Directory -Force -Path $bin | Out-Null
        New-Stub $(if ($a -eq $hostArch) { $Version } else { "WRONGARCH-$Version" }) (Join-Path $bin 'agentmesh.exe')
        Compress-Archive -LiteralPath (Join-Path $bin 'agentmesh.exe') -DestinationPath (Join-Path $d "agentmesh-$Tag-windows-$a.zip") -Force
        New-Stub $(if ($a -eq $hostArch) { $Version } else { "WRONGARCH-$Version" }) (Join-Path $bin 'agentmesh-mcponly.exe')
        Compress-Archive -LiteralPath (Join-Path $bin 'agentmesh-mcponly.exe') -DestinationPath (Join-Path $d "agentmesh-mcponly-$Tag-windows-$a.zip") -Force
        Remove-Item -Recurse -Force $bin
    }
    Copy-Item (Join-Path $Fx 'install.ps1') (Join-Path $d 'install.ps1')
    Write-Sums $d $Tag
}

# Build-Fixture: stub exe for two versions, zips, SHA256SUMS, signature, and
# the variants valid, tampered-zip, tampered-sums, tampered-sig,
# missing-entry, broken-exe (a zip whose agentmesh.exe cannot run), slow,
# no-windows-build (SHA256SUMS and signature but no zips, like a release with
# no Windows build) and no-sums (zips but no SHA256SUMS). Also
# install-placeholder.ps1 (a copy still holding the placeholder key), fakes
# holding stand-in openssl.cmd files, and fake Git for Windows layouts.
function Build-Fixture {
    New-Item -ItemType Directory -Force -Path $Fx | Out-Null
    Invoke-Ssl @('genpkey', '-algorithm', 'ed25519', '-out', (Join-Path $Work 'key.pem'))
    Invoke-Ssl @('pkey', '-in', (Join-Path $Work 'key.pem'), '-pubout', '-out', (Join-Path $Work 'key.pub'))
    Copy-Item (Join-Path $RepoRoot 'install.ps1') (Join-Path $Fx 'install.ps1')
    Set-KeyBlock (Join-Path $Fx 'install.ps1') (Get-Content -LiteralPath (Join-Path $Work 'key.pub') -Raw)
    Copy-Item (Join-Path $RepoRoot 'install.ps1') (Join-Path $Fx 'install-placeholder.ps1')
    Set-KeyBlock (Join-Path $Fx 'install-placeholder.ps1') ("-----BEGIN PUBLIC KEY-----`nREPLACED-BY-release/embed-key.sh`n-----END PUBLIC KEY-----")
    # fakes: OpenSSL 1.x; fakes3: claims OpenSSL 3 but every other call fails.
    $fakes = Join-Path $Fx 'fakes'; $fakes3 = Join-Path $Fx 'fakes3'
    New-Item -ItemType Directory -Force -Path $fakes, $fakes3 | Out-Null
    Set-Content -LiteralPath (Join-Path $fakes 'openssl.cmd') -Value '@echo OpenSSL 1.1.1w  11 Sep 2023'
    Set-Content -LiteralPath (Join-Path $fakes3 'openssl.cmd') -Value @('@echo off', 'if "%1"=="version" (echo OpenSSL 3.0.13 30 Jan 2024 & exit /b 0)', 'exit /b 1')
    # fakes-stderr: OpenSSL 3 that also writes a warning to stderr (found and
    # used); fakes1-stderr: OpenSSL 1.x that writes to stderr (reported as too old).
    $fakesErr = Join-Path $Fx 'fakes-stderr'; $fakes1Err = Join-Path $Fx 'fakes1-stderr'
    New-Item -ItemType Directory -Force -Path $fakesErr, $fakes1Err | Out-Null
    Set-Content -LiteralPath (Join-Path $fakesErr 'openssl.cmd') -Value @('@echo off', 'echo a configuration warning 1>&2', 'if "%1"=="version" (echo OpenSSL 3.0.13 30 Jan 2024 & exit /b 0)', 'exit /b 1')
    Set-Content -LiteralPath (Join-Path $fakes1Err 'openssl.cmd') -Value @('@echo off', 'echo a configuration warning 1>&2', 'echo OpenSSL 1.1.1w  11 Sep 2023')
    # fakegit: a Git for Windows ARM64 layout (clangarm64, no usr or mingw64
    # openssl) whose git.cmd reports its exec path; openssl.exe is a stub that
    # claims OpenSSL 3 and exits 0 for any call.
    if ($IsWin) {
        $fg = Join-Path $Fx 'fakegit'
        New-Item -ItemType Directory -Force -Path (Join-Path $fg 'cmd'), (Join-Path $fg 'mingw64\libexec\git-core'), (Join-Path $fg 'clangarm64\bin') | Out-Null
        Set-Content -LiteralPath (Join-Path $fg 'cmd\git.cmd') -Value "@echo $fg\mingw64\libexec\git-core"
        New-Stub 'OpenSSL 3.0.99 stub' (Join-Path $fg 'clangarm64\bin\openssl.exe')
        # fakeprograms: a Program Files directory holding a Git for Windows
        # with the same stub, for the ProgramW6432 lookup.
        $fp = Join-Path $Fx 'fakeprograms'
        New-Item -ItemType Directory -Force -Path (Join-Path $fp 'Git\clangarm64\bin') | Out-Null
        Copy-Item (Join-Path $fg 'clangarm64\bin\openssl.exe') (Join-Path $fp 'Git\clangarm64\bin\openssl.exe')
    }
    # probe-find-openssl.ps1 dot-sources the install.ps1 copy and reports what
    # Find-OpenSsl does (it runs on any OS, unlike Main's drive-path checks).
    [IO.File]::WriteAllText((Join-Path $Fx 'probe-find-openssl.ps1'), ". (Join-Path (Split-Path -Parent `$MyInvocation.MyCommand.Path) 'install.ps1')`ntry { `$f = Find-OpenSsl; Write-Output ('FOUND ' + `$f + ' Path=' + `$env:Path + ' PATH=' + `$env:PATH + ' ProgramFiles=' + `$env:ProgramFiles + ' ProgramW6432=' + `$env:ProgramW6432) } catch { Write-Output ('THREW: ' + `$_.Exception.Message) }`n")
    foreach ($tag in 'v9.0.0', 'v9.0.1') { New-Release 'valid' $tag $tag.Substring(1) }
    Set-Content -LiteralPath (Join-Path (Join-Path $Fx 'valid') 'latest') -Value 'v9.0.1'
    foreach ($v in 'tampered-zip', 'tampered-sums', 'tampered-sig', 'missing-entry', 'broken-exe', 'slow', 'no-windows-build', 'no-sums') {
        New-Item -ItemType Directory -Force -Path (Join-Path $Fx $v) | Out-Null
        Copy-Item -Recurse (Join-Path $Fx 'valid/v9.0.1') (Join-Path $Fx "$v/v9.0.1")
        Set-Content -LiteralPath (Join-Path $Fx "$v/latest") -Value 'v9.0.1'
    }
    foreach ($a in 'amd64', 'arm64') {
        Add-Byte (Join-Path $Fx "tampered-zip/v9.0.1/agentmesh-v9.0.1-windows-$a.zip")
        Add-Byte (Join-Path $Fx "tampered-zip/v9.0.1/agentmesh-mcponly-v9.0.1-windows-$a.zip")
    }
    foreach ($a in 'amd64', 'arm64') {
        Remove-Item -LiteralPath (Join-Path $Fx "no-windows-build/v9.0.1/agentmesh-v9.0.1-windows-$a.zip") -Force
        Remove-Item -LiteralPath (Join-Path $Fx "no-windows-build/v9.0.1/agentmesh-mcponly-v9.0.1-windows-$a.zip") -Force
    }
    Remove-Item -LiteralPath (Join-Path $Fx 'no-sums/v9.0.1/SHA256SUMS') -Force
    $sums = Join-Path $Fx 'tampered-sums/v9.0.1/SHA256SUMS'
    $lines = Get-Content -LiteralPath $sums
    $lines[0] = $(if ($lines[0][0] -eq 'f') { 'E' } else { 'f' }) + $lines[0].Substring(1)
    [IO.File]::WriteAllText($sums, ($lines -join "`n") + "`n")
    Add-Byte (Join-Path $Fx 'tampered-sig/v9.0.1/SHA256SUMS.sig')
    $me = Join-Path $Fx 'missing-entry/v9.0.1'
    [IO.File]::WriteAllText((Join-Path $me 'SHA256SUMS'), ((Get-Content -LiteralPath (Join-Path $me 'SHA256SUMS') | Where-Object { $_ -match ' install.ps1$' }) -join "`n") + "`n")
    Invoke-Ssl @('pkeyutl', '-sign', '-rawin', '-inkey', (Join-Path $Work 'key.pem'), '-in', (Join-Path $me 'SHA256SUMS'), '-out', (Join-Path $me 'SHA256SUMS.sig'))
    # broken-exe: correctly hashed and signed, but agentmesh.exe and
    # agentmesh-mcponly.exe are text.
    $be = Join-Path $Fx 'broken-exe/v9.0.1'
    $junk = Join-Path $Work 'junk'
    New-Item -ItemType Directory -Force -Path $junk | Out-Null
    Set-Content -LiteralPath (Join-Path $junk 'agentmesh.exe') -Value 'this is not an executable'
    Copy-Item -LiteralPath (Join-Path $junk 'agentmesh.exe') -Destination (Join-Path $junk 'agentmesh-mcponly.exe')
    foreach ($a in 'amd64', 'arm64') {
        Compress-Archive -LiteralPath (Join-Path $junk 'agentmesh.exe') -DestinationPath (Join-Path $be "agentmesh-v9.0.1-windows-$a.zip") -Force
        Compress-Archive -LiteralPath (Join-Path $junk 'agentmesh-mcponly.exe') -DestinationPath (Join-Path $be "agentmesh-mcponly-v9.0.1-windows-$a.zip") -Force
    }
    Write-Sums $be 'v9.0.1'
}

function Test-ServerUp {
    try { Invoke-WebRequest -Uri "$script:Base/" -UseBasicParsing -ErrorAction Stop | Out-Null; return $true }
    catch {
        # An HTTP error (the 404 for /) still proves the server answers; a
        # refused connection has no response. PowerShell 7's connection
        # exceptions have no Response property, hence the lookup.
        $p = $_.Exception.PSObject.Properties['Response']
        return [bool]($p -and $p.Value)
    }
}

function Start-Server {
    foreach ($attempt in 1..3) {
        if ($attempt -gt 1) { $script:Port = Get-Random -Minimum 20000 -Maximum 40000; $script:Base = "http://127.0.0.1:$script:Port" }
        $argList = @('-NoProfile', '-ExecutionPolicy', 'Bypass', '-File', (Quote-Arg (Join-Path (Join-Path $Here 'testdata') 'fixture-server.ps1')), '-Root', (Quote-Arg $Fx), '-Port', "$script:Port")
        $script:Server = Start-Process -FilePath $HostExe -ArgumentList $argList -PassThru @Hidden
        foreach ($i in 1..50) {
            if ($script:Server.HasExited) { break }
            if (Test-ServerUp) { return }
            Start-Sleep -Milliseconds 100
        }
        # Port taken, or the server crashed: stop it and try another port.
        Stop-Process -Id $script:Server.Id -Force -ErrorAction SilentlyContinue
        $script:Server = $null
    }
    throw 'fixture server did not start after 3 attempts'
}

function Test-Verify([string]$Dir) {
    $ssl = Get-OpenSsl3
    # Windows PowerShell 5.1 turns captured stderr into a terminating error
    # under 'Stop'; openssl writes to stderr on a bad signature.
    $eap = $ErrorActionPreference; $ErrorActionPreference = 'Continue'
    $global:LASTEXITCODE = 1
    try {
        & $ssl pkeyutl -verify -rawin -pubin -inkey (Join-Path $Work 'key.pub') -in (Join-Path $Dir 'SHA256SUMS') -sigfile (Join-Path $Dir 'SHA256SUMS.sig') 2>&1 | Out-Null
        $code = $LASTEXITCODE
    } finally { $ErrorActionPreference = $eap }
    return ($code -eq 0)
}

function Assert([string]$Name, [bool]$Ok) {
    if ($Ok) { $script:Pass++; Write-Host "PASS $Name" } else { $script:Fail++; Write-Host "FAIL $Name" }
}

# Get-Status returns the HTTP status of a request, 0 when there is none.
function Get-Status([string]$Url, [string]$Method) {
    $req = [System.Net.HttpWebRequest]::Create($Url); $req.Method = $Method; $req.AllowAutoRedirect = $false
    if ($Method -eq 'POST') { $req.ContentLength = 0 }
    try { $resp = $req.GetResponse() }
    catch [System.Net.WebException] { $resp = $_.Exception.Response }
    if (-not $resp) { return 0 }
    $code = [int]$resp.StatusCode
    $resp.Close()
    return $code
}

function ConvertTo-EncodedCommand([string]$Text) { return [Convert]::ToBase64String([Text.Encoding]::Unicode.GetBytes($Text)) }

# Get-ChildArgs builds the host arguments for one run mode:
#   file       -File <script> <args>                       (powershell -File)
#   iex        Get-Content -Raw <script> | Invoke-Expression    (irm | iex)
#   iex-dot    the same inside . { ... }
#   iex-catch  the same inside try/catch: prints THROWN: <message> and exits 7,
#              which proves a refusal is a throw and not an exit.
#   scriptblock  & ([scriptblock]::Create((Get-Content -Raw <script>))) <args>,
#              the documented form for passing arguments to a piped install.
# iex modes use -EncodedCommand so $PSCommandPath is empty, as in a pasted
# or piped run.
function Get-ChildArgs([string]$Mode, [string]$ScriptPath, [string[]]$ScriptArgs) {
    $q = $ScriptPath.Replace("'", "''")
    $load = "Get-Content -Raw -LiteralPath '$q' | Invoke-Expression"
    switch ($Mode) {
        'file'      { return @('-NoProfile', '-ExecutionPolicy', 'Bypass', '-File', $ScriptPath) + @($ScriptArgs) }
        'iex'       { $cmd = $load }
        'iex-dot'   { $cmd = ". { $load }" }
        'iex-catch' { $cmd = "try { $load } catch { Write-Output ('THROWN: ' + `$_.Exception.Message); exit 7 }" }
        'scriptblock' { $cmd = "& ([scriptblock]::Create((Get-Content -Raw -LiteralPath '$q'))) " + (@($ScriptArgs) -join ' ') }
        default     { throw "test-install.ps1: unknown run mode '$Mode'" }
    }
    return @('-NoProfile', '-ExecutionPolicy', 'Bypass', '-EncodedCommand', (ConvertTo-EncodedCommand $cmd))
}

# Invoke-Child runs a script in a child host and returns its exit code and
# combined output with every whitespace character removed, so a line the host
# wrapped still matches.
function Invoke-Child([string]$Mode, [string]$ScriptPath, [string[]]$ScriptArgs) {
    $childArgs = Get-ChildArgs $Mode $ScriptPath $ScriptArgs
    # Windows PowerShell 5.1 raises a terminating NativeCommandError for
    # captured stderr under $ErrorActionPreference = 'Stop'; relax it around
    # the child run only (every refusal writes its throw to stderr).
    $eap = $ErrorActionPreference; $ErrorActionPreference = 'Continue'
    try {
        $out = (& $HostExe @childArgs 2>&1 | ForEach-Object { "$_" }) -join "`n"
        $exit = $LASTEXITCODE
    } finally { $ErrorActionPreference = $eap }
    $out = $out -replace '\x1b\[[0-9;]*m', '' # pwsh 7 colors its error view
    $out = $out -replace '(?m)^\s*\| ?', '' # and wraps a long message onto '| ' lines (windows.yml run 37665370795)
    return @{ Exit = $exit; Out = $out; Squashed = ($out -replace '\s', '') }
}

# Invoke-Case runs a script of the fixture (install.ps1 unless ScriptName says
# otherwise) in a child host with the given environment and compares exit
# code and output. Env maps variable names to values for the child; a null or
# empty value removes the variable. Before and After are scriptblocks run in
# this process around the child; After returns the extra condition. A
# non-empty WantNotOut must be absent from the output.
function Invoke-Case([string]$Name, [int]$WantExit, [string]$WantOut, [hashtable]$Env, [string]$InstallDir, [scriptblock]$Before, [scriptblock]$After, [string]$Mode = 'file', [string]$ScriptName = 'install.ps1', [string[]]$ScriptArgs = @(), [string]$WantNotOut = '') {
    $map = @{ 'AGENTMESH_BASE_URL' = "$script:Base/valid"; 'AGENTMESH_VERSION' = ''; 'AGENTMESH_INSTALL_DIR' = $InstallDir; 'AGENTMESH_SKIP_SIGNATURE' = ''; 'AGENTMESH_TEST_OSARCH' = '' }
    if ($Env) { foreach ($k in $Env.Keys) { $map[$k] = $Env[$k] } }
    # 64-bit Windows resets a starting 64-bit process's ProgramFiles from
    # ProgramW6432, so an override has to set both to reach the child
    # (windows.yml runs 37663250838 and 37664428742), unless the case sets
    # ProgramW6432 itself.
    if ($IsWin -and $map.ContainsKey('ProgramFiles') -and -not $map.ContainsKey('ProgramW6432')) { $map['ProgramW6432'] = $map['ProgramFiles'] }
    $saved = Set-EnvMap $map
    try {
        if ($Before) { & $Before }
        $r = Invoke-Child $Mode (Join-Path $Fx $ScriptName) $ScriptArgs
        $extra = if ($After) { [bool](& $After) } else { $true }
        $absent = (-not $WantNotOut) -or (-not $r.Squashed.Contains(($WantNotOut -replace '\s', '')))
        if ($r.Exit -eq $WantExit -and $r.Squashed.Contains(($WantOut -replace '\s', '')) -and $extra -and $absent) { $script:Pass++; Write-Host "PASS $Name" }
        else { $script:Fail++; Write-Host "FAIL $Name (exit=$($r.Exit) want=$WantExit extra=$extra absent=$absent)"; Write-Host ($r.Out -replace '(?m)^', '    ') }
    } finally {
        Restore-EnvMap $saved
    }
}

function Get-UserPathEntries { return @(([Environment]::GetEnvironmentVariable('Path', 'User') + '') -split ';' | Where-Object { $_ }) }

# Get-KeyBlockState reads the key block of a script: Count of BEGIN and END
# marker lines, Ordered (BEGIN before END, one each), and Pem, the lines of the
# here-string between the '@ delimiters joined with LF (or $null).
function Get-KeyBlockState([string]$Script) {
    $lines = @(Get-Content -LiteralPath $Script)
    $begin = @(0..($lines.Count - 1) | Where-Object { $lines[$_] -ceq '# BEGIN agentmesh release public key' })
    $end = @(0..($lines.Count - 1) | Where-Object { $lines[$_] -ceq '# END agentmesh release public key' })
    $state = @{ Begin = $begin.Count; End = $end.Count; Ordered = $false; Pem = $null }
    if ($begin.Count -eq 1 -and $end.Count -eq 1 -and $begin[0] -lt $end[0]) {
        $state.Ordered = $true
        $inner = @(if ($end[0] - $begin[0] -ge 2) { $lines[($begin[0] + 1)..($end[0] - 1)] })
        if ($inner.Count -ge 3 -and $inner[0] -ceq "`$PubKeyPem = @'" -and $inner[-1] -ceq "'@") {
            $state.Pem = (@($inner[1..($inner.Count - 2)]) -join "`n").Trim()
        }
    }
    return $state
}

# Test-KeyBlock is the key-block check of the real install.ps1: both markers
# once, in order, around a block that holds either the placeholder or the PEM
# of the committed release/agentmesh-release-ed25519.pub (when that exists).
# Returns $null when it holds, else the reason.
function Test-KeyBlock {
    $st = Get-KeyBlockState (Join-Path $RepoRoot 'install.ps1')
    if ($st.Begin -ne 1 -or $st.End -ne 1) { return "install.ps1 holds the key markers $($st.Begin) and $($st.End) times, want once each" }
    if (-not $st.Ordered) { return 'install.ps1 has the END marker before the BEGIN marker' }
    if ($null -eq $st.Pem) { return "install.ps1's key block is not a `$PubKeyPem here-string" }
    $placeholder = "-----BEGIN PUBLIC KEY-----`nREPLACED-BY-release/embed-key.sh`n-----END PUBLIC KEY-----"
    if ($st.Pem -ceq $placeholder) { return $null }
    $pub = Join-Path $RepoRoot 'release/agentmesh-release-ed25519.pub'
    if (-not (Test-Path -LiteralPath $pub)) { return 'install.ps1 holds a key but release/agentmesh-release-ed25519.pub is missing' }
    $want = ((Get-Content -LiteralPath $pub -Raw) -replace "`r", '').Trim()
    if ($st.Pem -ceq $want) { return $null }
    return 'install.ps1 holds a key that differs from release/agentmesh-release-ed25519.pub'
}

function Invoke-SelfTest {
    # key-block runs first, before Build-Fixture: a broken marker must print a
    # FAIL line of its own, not die inside Set-KeyBlock.
    $kb = Test-KeyBlock
    Assert "key-block$(if ($kb) { ": $kb" })" ($null -eq $kb)
    # Get-KeyBlockState and Test-KeyBlock against planted scripts.
    $kbDir = Join-Path $Work 'keyblock'
    New-Item -ItemType Directory -Force -Path $kbDir | Out-Null
    $kbOk = "# BEGIN agentmesh release public key`n`$PubKeyPem = @'`n-----BEGIN PUBLIC KEY-----`nREPLACED-BY-release/embed-key.sh`n-----END PUBLIC KEY-----`n'@`n# END agentmesh release public key`n"
    $kbCases = [ordered]@{
        'ok'            = @($kbOk, 1, 1, $true, $true)
        'no-end'        = @(($kbOk -replace '# END agentmesh release public key\n', ''), 1, 0, $false, $false)
        'no-begin'      = @(($kbOk -replace '# BEGIN agentmesh release public key\n', ''), 0, 1, $false, $false)
        'duplicated'    = @(($kbOk + $kbOk), 2, 2, $false, $false)
        'end-first'     = @(("# END agentmesh release public key`n" + $kbOk.Replace("# END agentmesh release public key`n", '')), 1, 1, $false, $false)
        'near-miss'     = @(($kbOk -replace 'agentmesh release public key', 'agentbus release public key'), 0, 0, $false, $false)
        'not-here-string' = @("# BEGIN agentmesh release public key`n`$PubKeyPem = 'x'`n# END agentmesh release public key`n", 1, 1, $true, $false)
    }
    foreach ($name in $kbCases.Keys) {
        $c = $kbCases[$name]
        $f = Join-Path $kbDir "$name.ps1"
        [IO.File]::WriteAllText($f, $c[0])
        $st = Get-KeyBlockState $f
        $gotPem = $null -ne $st.Pem
        Assert "self: key-block state $name" (($st.Begin -eq $c[1]) -and ($st.End -eq $c[2]) -and ($st.Ordered -eq $c[3]) -and ($gotPem -eq $c[4]))
    }
    Build-Fixture
    $v = Join-Path $Fx 'valid/v9.0.1'
    Assert 'self: sums list five files' (@(Get-Content -LiteralPath (Join-Path $v 'SHA256SUMS')).Count -eq 5)
    Assert 'self: sums name the mcponly zips' ((@(Get-Content -LiteralPath (Join-Path $v 'SHA256SUMS')) | Where-Object { $_ -match ' agentmesh-mcponly-v9\.0\.1-windows-(amd64|arm64)\.zip$' }).Count -eq 2)
    Assert 'self: tampered-zip differs from valid in the mcponly zip too' ((Get-FileHash -LiteralPath (Join-Path $v 'agentmesh-mcponly-v9.0.1-windows-amd64.zip')).Hash -ne (Get-FileHash -LiteralPath (Join-Path $Fx 'tampered-zip/v9.0.1/agentmesh-mcponly-v9.0.1-windows-amd64.zip')).Hash)
    Assert 'self: valid signature verifies' (Test-Verify $v)
    Assert 'self: tampered-sig fails' (-not (Test-Verify (Join-Path $Fx 'tampered-sig/v9.0.1')))
    Assert 'self: tampered-sums fails' (-not (Test-Verify (Join-Path $Fx 'tampered-sums/v9.0.1')))
    Assert 'self: tampered-zip keeps sums' ((Get-FileHash -LiteralPath (Join-Path $v 'SHA256SUMS')).Hash -eq (Get-FileHash -LiteralPath (Join-Path $Fx 'tampered-zip/v9.0.1/SHA256SUMS')).Hash)
    Assert 'self: tampered-zip differs from valid' ((Get-FileHash -LiteralPath (Join-Path $v 'agentmesh-v9.0.1-windows-amd64.zip')).Hash -ne (Get-FileHash -LiteralPath (Join-Path $Fx 'tampered-zip/v9.0.1/agentmesh-v9.0.1-windows-amd64.zip')).Hash)
    Assert 'self: missing-entry verifies and lacks zips' ((Test-Verify (Join-Path $Fx 'missing-entry/v9.0.1')) -and -not ((Get-Content -LiteralPath (Join-Path $Fx 'missing-entry/v9.0.1/SHA256SUMS')) -match 'windows'))
    $be = Join-Path $Fx 'broken-exe/v9.0.1'
    Assert 'self: broken-exe verifies and hashes its own zips' ((Test-Verify $be) -and (@(Get-Content -LiteralPath (Join-Path $be 'SHA256SUMS')) -contains ((Get-FileHash -Algorithm SHA256 -LiteralPath (Join-Path $be 'agentmesh-v9.0.1-windows-amd64.zip')).Hash.ToLower() + '  agentmesh-v9.0.1-windows-amd64.zip')))
    Assert 'self: broken-exe differs from valid' ((Get-FileHash -LiteralPath (Join-Path $be 'agentmesh-v9.0.1-windows-amd64.zip')).Hash -ne (Get-FileHash -LiteralPath (Join-Path $v 'agentmesh-v9.0.1-windows-amd64.zip')).Hash)
    $nwb = Join-Path $Fx 'no-windows-build/v9.0.1'
    Assert 'self: no-windows-build keeps SHA256SUMS and its signature but has no zip' ((Test-Verify $nwb) -and (@(Get-ChildItem -LiteralPath $nwb -Filter '*.zip').Count -eq 0))
    $ns = Join-Path $Fx 'no-sums/v9.0.1'
    Assert 'self: no-sums keeps the four zips but has no SHA256SUMS' ((@(Get-ChildItem -LiteralPath $ns -Filter '*.zip').Count -eq 4) -and -not (Test-Path -LiteralPath (Join-Path $ns 'SHA256SUMS')))
    $pem = Get-Content -LiteralPath (Join-Path $Work 'key.pub')
    Assert 'self: install.ps1 copy carries the throwaway key' ((Get-Content -LiteralPath (Join-Path $Fx 'install.ps1') -Raw).Contains($pem[1]))
    $ph = Get-Content -LiteralPath (Join-Path $Fx 'install-placeholder.ps1') -Raw
    Assert 'self: placeholder copy holds the placeholder and the rest of the script' ($ph.Contains("`nREPLACED-BY-release/embed-key.sh`n") -and -not $ph.Contains($pem[1]) -and $ph.Contains('function Main'))
    Assert 'self: install.ps1 copy differs from the repo only in the key block' (@(Get-Content -LiteralPath (Join-Path $Fx 'install.ps1')).Count -eq @(Get-Content -LiteralPath (Join-Path $RepoRoot 'install.ps1')).Count)
    $threw = $false
    try { Set-KeyBlock (Join-Path $Fx 'fakes/openssl.cmd') 'x' } catch { $threw = $true }
    Assert 'self: Set-KeyBlock refuses a file without markers' $threw
    Expand-Archive -LiteralPath (Join-Path $Fx "valid/v9.0.0/agentmesh-v9.0.0-windows-$(Get-HostArch).zip") -DestinationPath (Join-Path $Work 'x') -Force
    if (-not $IsWin) { & chmod +x (Join-Path $Work 'x/agentmesh.exe') } # Expand-Archive drops the mode on Unix
    Assert 'self: stub prints its version' ((& (Join-Path $Work 'x/agentmesh.exe') version) -eq '9.0.0')
    $other = if ((Get-HostArch) -eq 'amd64') { 'arm64' } else { 'amd64' }
    Expand-Archive -LiteralPath (Join-Path $Fx "valid/v9.0.0/agentmesh-v9.0.0-windows-$other.zip") -DestinationPath (Join-Path $Work 'y') -Force
    if (-not $IsWin) { & chmod +x (Join-Path $Work 'y/agentmesh.exe') }
    Expand-Archive -LiteralPath (Join-Path $Fx "valid/v9.0.0/agentmesh-mcponly-v9.0.0-windows-$(Get-HostArch).zip") -DestinationPath (Join-Path $Work 'm') -Force
    if (-not $IsWin) { & chmod +x (Join-Path $Work 'm/agentmesh-mcponly.exe') }
    Assert 'self: mcponly zip holds only agentmesh-mcponly.exe, which prints its version' ((@(Get-ChildItem -LiteralPath (Join-Path $Work 'm') | ForEach-Object { $_.Name }) -join ',') -eq 'agentmesh-mcponly.exe' -and ((& (Join-Path $Work 'm/agentmesh-mcponly.exe') version) -eq '9.0.0'))
    Assert 'self: the non-host-arch zip holds a stub that reports WRONGARCH' ((& (Join-Path $Work 'y/agentmesh.exe') version) -eq 'WRONGARCH-9.0.0')
    if ($IsWin) {
        $fake3 = Join-Path $Fx 'fakes3/openssl.cmd'
        $ver3 = (& $fake3 version | Select-Object -First 1)
        & $fake3 pkeyutl | Out-Null
        Assert 'self: fakes3 openssl claims version 3 and fails everything else' (("$ver3" -like 'OpenSSL 3*') -and ($LASTEXITCODE -eq 1))
        Assert 'self: fakes openssl claims version 1' ((& (Join-Path $Fx 'fakes/openssl.cmd') version) -like 'OpenSSL 1.*')
    }

    # The environment helpers and the child runner.
    $before = [Environment]::GetEnvironmentVariable('AGENTMESH_VERSION')
    [Environment]::SetEnvironmentVariable('AGENTMESH_VERSION', 'keep-me')
    [Environment]::SetEnvironmentVariable('AGENTMESH_SELFTEST_B', 'b')
    try {
        $s = Set-EnvMap @{ 'AGENTMESH_VERSION' = 'changed'; 'AGENTMESH_SELFTEST_A' = 'a'; 'AGENTMESH_SELFTEST_B' = '' }
        $inside = ([Environment]::GetEnvironmentVariable('AGENTMESH_VERSION') -eq 'changed') -and ([Environment]::GetEnvironmentVariable('AGENTMESH_SELFTEST_A') -eq 'a') -and ($null -eq [Environment]::GetEnvironmentVariable('AGENTMESH_SELFTEST_B'))
        Restore-EnvMap $s
        Assert 'self: Set-EnvMap sets, empties and Restore-EnvMap restores' ($inside -and ([Environment]::GetEnvironmentVariable('AGENTMESH_VERSION') -eq 'keep-me') -and ($null -eq [Environment]::GetEnvironmentVariable('AGENTMESH_SELFTEST_A')) -and ([Environment]::GetEnvironmentVariable('AGENTMESH_SELFTEST_B') -eq 'b'))
    } finally {
        [Environment]::SetEnvironmentVariable('AGENTMESH_VERSION', $(if ($null -eq $before) { [NullString]::Value } else { $before }))
        [Environment]::SetEnvironmentVariable('AGENTMESH_SELFTEST_A', [NullString]::Value)
        [Environment]::SetEnvironmentVariable('AGENTMESH_SELFTEST_B', [NullString]::Value)
    }
    $probe = Join-Path $Fx 'probe.ps1'
    [IO.File]::WriteAllText($probe, "Write-Output ('args=' + `$args.Count + ' v=' + `$env:AGENTMESH_VERSION)`nif (`$env:AGENTMESH_SELFTEST_FAIL) { throw 'boom message' }`n")
    $s = Set-EnvMap @{ 'AGENTMESH_VERSION' = 'v1.2.3'; 'AGENTMESH_SELFTEST_FAIL' = '' }
    try {
        $r = Invoke-Child 'file' $probe @('a', 'b')
        Assert 'self: Invoke-Child file mode passes arguments and environment' (($r.Exit -eq 0) -and $r.Squashed.Contains('args=2v=v1.2.3'))
        $r = Invoke-Child 'scriptblock' $probe @('-McpOnly')
        Assert 'self: Invoke-Child scriptblock mode passes the argument to the script' (($r.Exit -eq 0) -and $r.Squashed.Contains('args=1v=v1.2.3'))
        $r = Invoke-Child 'scriptblock' $probe @()
        Assert 'self: Invoke-Child scriptblock mode runs the script with no arguments' (($r.Exit -eq 0) -and $r.Squashed.Contains('args=0v=v1.2.3'))
        foreach ($m in 'iex', 'iex-dot') {
            $r = Invoke-Child $m $probe @()
            Assert "self: Invoke-Child $m mode runs the script with no arguments" (($r.Exit -eq 0) -and $r.Squashed.Contains('args=0v=v1.2.3'))
        }
        [Environment]::SetEnvironmentVariable('AGENTMESH_SELFTEST_FAIL', '1')
        $r = Invoke-Child 'file' $probe @()
        Assert 'self: Invoke-Child file mode reports a throw as exit 1 with the message' (($r.Exit -eq 1) -and $r.Squashed.Contains('boommessage'))
        $r = Invoke-Child 'iex-catch' $probe @()
        Assert 'self: Invoke-Child iex-catch mode proves the throw (exit 7)' (($r.Exit -eq 7) -and $r.Squashed.Contains('THROWN:boommessage'))
    } finally { Restore-EnvMap $s }
    $threw = $false
    try { Get-ChildArgs 'bogus' $probe @() | Out-Null } catch { $threw = $true }
    Assert 'self: Get-ChildArgs refuses an unknown mode' $threw

    # Invoke-Case itself: a match counts as a pass, any mismatch as a failure
    # (exit code, output, extra condition); the counters are put back after.
    $p0 = $script:Pass; $f0 = $script:Fail
    Invoke-Case 'self-probe-match' 1 'boom   message' @{ 'AGENTMESH_SELFTEST_FAIL' = '1' } '' $null { $true } 'file' 'probe.ps1'
    $gotPass = $script:Pass - $p0
    Invoke-Case 'self-probe-wrong-exit (expected FAIL, not counted)' 0 'boommessage' @{ 'AGENTMESH_SELFTEST_FAIL' = '1' } '' $null $null 'file' 'probe.ps1'
    Invoke-Case 'self-probe-wrong-output (expected FAIL, not counted)' 1 'not in the output' @{ 'AGENTMESH_SELFTEST_FAIL' = '1' } '' $null $null 'file' 'probe.ps1'
    Invoke-Case 'self-probe-wrong-extra (expected FAIL, not counted)' 1 'boommessage' @{ 'AGENTMESH_SELFTEST_FAIL' = '1' } '' $null { $false } 'file' 'probe.ps1'
    Invoke-Case -Name 'self-probe-forbidden-output-present (expected FAIL, not counted)' -WantExit 1 -WantOut 'boommessage' -Env @{ 'AGENTMESH_SELFTEST_FAIL' = '1' } -InstallDir '' -Before $null -After $null -Mode 'file' -ScriptName 'probe.ps1' -WantNotOut 'boom message'
    $gotFail = $script:Fail - $f0
    $script:Pass = $p0; $script:Fail = $f0
    Assert 'self: Invoke-Case passes one match and fails four mismatches' (($gotPass -eq 1) -and ($gotFail -eq 4))
    Assert 'self: Invoke-Case left no AGENTMESH_ variable behind' (-not (@('AGENTMESH_BASE_URL', 'AGENTMESH_INSTALL_DIR', 'AGENTMESH_SELFTEST_FAIL', 'AGENTMESH_SKIP_SIGNATURE', 'AGENTMESH_TEST_OSARCH') | Where-Object { [Environment]::GetEnvironmentVariable($_) }))

    # install.ps1's own entry point under every run form. The refusals tested
    # fire first in Main, so these run on any OS.
    Invoke-Case 'self: -File runs Main' 1 'AGENTMESH_SKIP_SIGNATURE must be 1 or unset' @{ 'AGENTMESH_SKIP_SIGNATURE' = 'yes' } '' $null $null
    Invoke-Case 'self: iex runs Main' 1 'AGENTMESH_SKIP_SIGNATURE must be 1 or unset' @{ 'AGENTMESH_SKIP_SIGNATURE' = 'yes' } '' $null $null 'iex'
    Invoke-Case 'self: . { iex } runs Main' 1 'AGENTMESH_SKIP_SIGNATURE must be 1 or unset' @{ 'AGENTMESH_SKIP_SIGNATURE' = 'yes' } '' $null $null 'iex-dot'
    # The argument refusal fires first in Main, so it runs on any OS too.
    Invoke-Case 'self: an unknown argument is refused with the usage text' 1 'usage: install.ps1 [-McpOnly]; configure it with AGENTMESH_VERSION' @{} '' $null $null 'file' 'install.ps1' @('-Bogus')
    Invoke-Case 'self: -McpOnly twice is refused with the usage text' 1 'usage: install.ps1 [-McpOnly]' @{} '' $null $null 'scriptblock' 'install.ps1' @('-McpOnly', '-McpOnly')
    Invoke-Case 'self: -McpOnly reaches Main (the next refusal is the environment one)' 1 'AGENTMESH_SKIP_SIGNATURE must be 1 or unset' @{ 'AGENTMESH_SKIP_SIGNATURE' = 'yes' } '' $null $null 'scriptblock' 'install.ps1' @('-McpOnly') -WantNotOut 'usage:'
    Invoke-Case 'self: iex refusal is a throw' 7 'THROWN: agentmesh install: AGENTMESH_SKIP_SIGNATURE must be 1 or unset' @{ 'AGENTMESH_SKIP_SIGNATURE' = 'yes' } '' $null $null 'iex-catch'

    # Find-OpenSsl with nothing on PATH and ProgramFiles unset must reach its
    # own "none was found" message, not a Join-Path binding error.
    $emptyDir = Join-Path $Work 'empty-path'
    New-Item -ItemType Directory -Force -Path $emptyDir | Out-Null
    $pathVar = if ($IsWin) { 'Path' } else { 'PATH' }
    $noPrograms = Join-Path $Work 'no-programs'
    Invoke-Case 'self: Find-OpenSsl with no OpenSSL on PATH or under ProgramFiles says none was found' 0 'THREW: agentmesh install: OpenSSL 3 is required to verify the release signature and none was found' @{ $pathVar = $emptyDir; 'ProgramFiles' = $noPrograms } '' $null $null 'file' 'probe-find-openssl.ps1'

    Start-Server
    $srv = $script:Server
    $req = [System.Net.HttpWebRequest]::Create("$Base/valid/releases/latest"); $req.Method = 'HEAD'; $req.AllowAutoRedirect = $false
    $resp = $req.GetResponse(); $loc = $resp.Headers['Location']; $resp.Close()
    Assert 'self: server redirects latest' ($loc -like '*/valid/releases/tag/v9.0.1')
    $got = Join-Path $Work 'served-sums'
    Invoke-WebRequest -Uri "$Base/valid/releases/download/v9.0.1/SHA256SUMS" -UseBasicParsing -OutFile $got
    Assert 'self: server serves SHA256SUMS byte for byte' ((Get-FileHash -LiteralPath $got).Hash -eq (Get-FileHash -LiteralPath (Join-Path $v 'SHA256SUMS')).Hash)
    Assert 'self: server answers HEAD of a download with 200' ((Get-Status "$Base/valid/releases/download/v9.0.1/SHA256SUMS" 'HEAD') -eq 200)
    Assert 'self: server answers an unknown asset with 404' ((Get-Status "$Base/valid/releases/download/v9.0.1/nope.zip" 'GET') -eq 404)
    Assert 'self: server answers an unknown variant with 404' ((Get-Status "$Base/nope/releases/latest" 'GET') -eq 404)
    Assert 'self: server answers an unknown path with 404' ((Get-Status "$Base/valid/other" 'GET') -eq 404)
    Assert 'self: server refuses POST with 405' ((Get-Status "$Base/valid/releases/latest" 'POST') -eq 405)
    Cleanup
    Assert 'self: cleanup stopped the server' ($srv.HasExited)
    Assert 'self: cleanup removed the work directory' (-not (Test-Path -LiteralPath $Work))
    $cur = Get-RawUserPath
    Assert 'self: user PATH restored' (($cur.Value -eq $SavedUserPath.Value) -and ($cur.Kind -eq $SavedUserPath.Kind))
}

function Invoke-Cases {
    $dir = Join-Path $Work 'bin'
    $noGit = @{ 'Path' = "$env:SystemRoot\System32;$env:SystemRoot"; 'ProgramFiles' = (Join-Path $Work 'no-programs') }
    $fakePath = @{ 'Path' = (Join-Path $Fx 'fakes') + ";$env:SystemRoot\System32;$env:SystemRoot"; 'ProgramFiles' = (Join-Path $Work 'no-programs') }
    $fake3Path = @{ 'Path' = (Join-Path $Fx 'fakes3') + ";$env:SystemRoot\System32;$env:SystemRoot"; 'ProgramFiles' = (Join-Path $Work 'no-programs') }
    Invoke-Case 'valid' 0 'installed agentmesh 9.0.1' @{} $dir $null { (& (Join-Path $dir 'agentmesh.exe') version) -eq '9.0.1' }
    Invoke-Case 'path-added' 0 'to your user PATH' @{} (Join-Path $Work 'bin2') $null { (Get-UserPathEntries) -contains (Join-Path $Work 'bin2') }
    # A %VAR% entry in the user Path survives the edit, and the value stays
    # REG_EXPAND_SZ.
    $dirX = Join-Path $Work 'bin-expand'
    Invoke-Case 'path-keeps-expand-entries' 0 'to your user PATH' @{} $dirX {
        $raw = Get-RawUserPath
        Set-RawUserPath @{ Value = ('%USERPROFILE%\agentmesh-itest-marker;' + $raw.Value); Kind = [Microsoft.Win32.RegistryValueKind]::ExpandString }
    } {
        $raw = Get-RawUserPath
        $raw.Value.Contains('%USERPROFILE%\agentmesh-itest-marker') -and ($raw.Kind -eq [Microsoft.Win32.RegistryValueKind]::ExpandString) -and $raw.Value.Contains($dirX)
    }
    # The directory already on the user PATH with a trailing backslash is the
    # same entry: it is not added a second time. The user PATH is put back by
    # After (and again by Cleanup).
    $dirT = Join-Path $Work 'bin-trailing'
    $script:TrailSavedPath = $null
    Invoke-Case -Name 'path-trailing-backslash-not-duplicated' -WantExit 0 -WantOut 'installed agentmesh 9.0.1' -Env @{} -InstallDir $dirT -Before {
        $script:TrailSavedPath = Get-RawUserPath
        $joined = (@($script:TrailSavedPath.Value, ($dirT + '\')) | Where-Object { $_ }) -join ';'
        Set-RawUserPath @{ Value = $joined; Kind = [Microsoft.Win32.RegistryValueKind]::ExpandString }
    } -After {
        $n = @(Get-UserPathEntries | Where-Object { $_.TrimEnd('\') -eq $dirT }).Count
        Set-RawUserPath $script:TrailSavedPath
        $n -eq 1
    } -WantNotOut 'to your user PATH'
    # v1 sibling (Review Focus 2): an agentbus.exe in Programs\agentbus next to
    # the v2 directory, listed on the user PATH, is never read, replaced or
    # removed. The user PATH is put back by After (and again by Cleanup).
    $v1Dir = Join-Path (Join-Path $Work 'Programs') 'agentbus'
    $v1Exe = Join-Path $v1Dir 'agentbus.exe'
    $v2Dir = Join-Path (Join-Path $Work 'Programs') 'agentmesh'
    $script:V1Hash = $null; $script:V1SavedPath = $null
    Invoke-Case 'v1-sibling-untouched' 0 'installed agentmesh 9.0.1' @{} $v2Dir {
        New-Item -ItemType Directory -Force -Path $v1Dir | Out-Null
        New-Stub '1.0.0' $v1Exe
        $script:V1Hash = (Get-FileHash -Algorithm SHA256 -LiteralPath $v1Exe).Hash
        $script:V1SavedPath = Get-RawUserPath
        $joined = (@($script:V1SavedPath.Value, $v1Dir) | Where-Object { $_ }) -join ';'
        Set-RawUserPath @{ Value = $joined; Kind = [Microsoft.Win32.RegistryValueKind]::ExpandString }
    } {
        $files = @(Get-ChildItem -LiteralPath $v1Dir -Force | ForEach-Object { $_.Name })
        $hashSame = (Test-Path -LiteralPath $v1Exe) -and ((Get-FileHash -Algorithm SHA256 -LiteralPath $v1Exe).Hash -eq $script:V1Hash)
        $pathOnce = @(Get-UserPathEntries | Where-Object { $_ -eq $v1Dir }).Count -eq 1
        $v2Added = (Get-UserPathEntries) -contains $v2Dir
        Set-RawUserPath $script:V1SavedPath
        $hashSame -and ($files.Count -eq 1) -and ($files[0] -eq 'agentbus.exe') -and $pathOnce -and $v2Added
    }
    Invoke-Case 'pinned-version' 0 'installed agentmesh 9.0.0' @{ 'AGENTMESH_VERSION' = 'v9.0.0' } $dir $null $null
    Invoke-Case 'version-no-v' 1 'version must look like vX.Y.Z' @{ 'AGENTMESH_VERSION' = '9.0.0' } $dir $null $null
    Invoke-Case 'latest-404' 1 'could not determine the latest release' @{ 'AGENTMESH_BASE_URL' = "$Base/nope" } $dir $null $null
    Invoke-Case 'tampered-zip' 1 'checksum mismatch' @{ 'AGENTMESH_BASE_URL' = "$Base/tampered-zip" } $dir $null $null
    Invoke-Case 'tampered-sums' 1 'signature check of SHA256SUMS failed' @{ 'AGENTMESH_BASE_URL' = "$Base/tampered-sums" } $dir $null $null
    Invoke-Case 'tampered-sig' 1 'signature check of SHA256SUMS failed' @{ 'AGENTMESH_BASE_URL' = "$Base/tampered-sig" } $dir $null $null
    Invoke-Case 'sums-missing-entry' 1 'SHA256SUMS has no entry for' @{ 'AGENTMESH_BASE_URL' = "$Base/missing-entry" } $dir $null $null
    # A 404 for the zip is a release from before the Windows builds; a 404 for
    # anything else (here SHA256SUMS) stays a plain download failure.
    Invoke-Case -Name 'release-without-windows-build' -WantExit 1 -WantOut 'release v9.0.1 has no Windows build: agentmesh-v9.0.1-windows-' -Env @{ 'AGENTMESH_BASE_URL' = "$Base/no-windows-build" } -InstallDir $dir -Before $null -After $null -WantNotOut 'download failed'
    Invoke-Case -Name 'sums-download-404-is-a-download-failure' -WantExit 1 -WantOut "download failed: $Base/no-sums/releases/download/v9.0.1/SHA256SUMS" -Env @{ 'AGENTMESH_BASE_URL' = "$Base/no-sums" } -InstallDir $dir -Before $null -After $null -WantNotOut 'no Windows build'
    Invoke-Case 'no-openssl' 1 'none was found' $noGit $dir $null $null
    $fakeErrPath = @{ 'Path' = (Join-Path $Fx 'fakes-stderr') + ";$env:SystemRoot\System32;$env:SystemRoot"; 'ProgramFiles' = (Join-Path $Work 'no-programs') }
    $fake1ErrPath = @{ 'Path' = (Join-Path $Fx 'fakes1-stderr') + ";$env:SystemRoot\System32;$env:SystemRoot"; 'ProgramFiles' = (Join-Path $Work 'no-programs') }
    $fakeGitPath = @{ 'Path' = (Join-Path $Fx 'fakegit\cmd') + ";$env:SystemRoot\System32;$env:SystemRoot"; 'ProgramFiles' = (Join-Path $Work 'no-programs') }
    Invoke-Case 'openssl-stderr-warning-still-found' 1 'signature check of SHA256SUMS failed' $fakeErrPath $dir $null $null
    Invoke-Case 'openssl-too-old-with-stderr' 1 'OpenSSL 1.1.1w' $fake1ErrPath $dir $null $null
    Invoke-Case 'git-clangarm64-openssl-found' 0 'installed agentmesh 9.0.1' $fakeGitPath $dir $null $null
    # No 'ProgramFiles unset' case: a 64-bit Windows child gets ProgramFiles
    # from ProgramW6432 (see Invoke-Case), and no-openssl covers an empty one.
    # A 32-bit PowerShell sees ProgramFiles as Program Files (x86) and the
    # 64-bit Git only under ProgramW6432. The probe prints both variables: if
    # the child's ProgramFiles was reset to ProgramW6432 as well, this proves
    # only that a Git under the ProgramW6432 root is found, not which lookup
    # found it.
    $fakePrograms = Join-Path $Fx 'fakeprograms'
    Invoke-Case 'git-under-programw6432-found' 0 ('FOUND ' + (Join-Path $fakePrograms 'Git\clangarm64\bin\openssl.exe')) @{ 'Path' = "$env:SystemRoot\System32;$env:SystemRoot"; 'ProgramFiles' = (Join-Path $Work 'no-programs'); 'ProgramW6432' = $fakePrograms } '' $null $null 'file' 'probe-find-openssl.ps1'
    # The same lookup in this process, where no process start can reset
    # ProgramFiles: the two variables stay distinct, so only the ProgramW6432
    # branch can find the stub. Dot-sourcing install.ps1 inside the block
    # defines its functions there and skips Main ($PSCommandPath is set).
    $inProc = $null
    $saved = Set-EnvMap @{ 'Path' = "$env:SystemRoot\System32;$env:SystemRoot"; 'ProgramFiles' = (Join-Path $Work 'no-programs'); 'ProgramW6432' = $fakePrograms }
    try { $inProc = & { . (Join-Path $Fx 'install.ps1'); Find-OpenSsl } } catch { $inProc = "THREW: $($_.Exception.Message)" } finally { Restore-EnvMap $saved }
    Assert 'find-openssl-in-process-uses-programw6432' ("$inProc" -eq (Join-Path $fakePrograms 'Git\clangarm64\bin\openssl.exe'))
    if ("$inProc" -ne (Join-Path $fakePrograms 'Git\clangarm64\bin\openssl.exe')) { Write-Host "    Find-OpenSsl returned: '$inProc'" }
    Invoke-Case 'openssl-too-old' 1 'OpenSSL 1.1.1w' $fakePath $dir $null $null
    Invoke-Case 'skip-signature-valid' 0 'skipping the signature check' ($noGit + @{ 'AGENTMESH_SKIP_SIGNATURE' = '1' }) $dir $null $null
    Invoke-Case 'skip-signature-tampered' 1 'checksum mismatch' @{ 'AGENTMESH_SKIP_SIGNATURE' = '1'; 'AGENTMESH_BASE_URL' = "$Base/tampered-zip" } $dir $null $null
    Invoke-Case 'skip-signature-bad-value' 1 'AGENTMESH_SKIP_SIGNATURE must be 1 or unset' @{ 'AGENTMESH_SKIP_SIGNATURE' = 'yes' } $dir $null $null
    Invoke-Case 'unknown-arch' 1 'unsupported architecture: Riscv64' @{ 'AGENTMESH_TEST_OSARCH' = 'Riscv64' } $dir $null $null
    Invoke-Case 'relative-dir' 1 'must be an absolute path' @{} 'bin' $null $null
    # Reinstalls and upgrades. $dir holds 9.0.1 here; the installer reports a
    # same-version reinstall, an upgrade from the version the old binary
    # printed, or a plain upgrade when the old binary did not run. The
    # reinstall also proves the PATH edit is idempotent: $dir, added by
    # "valid", is still listed exactly once.
    Invoke-Case -Name 'reinstall-same-version' -WantExit 0 -WantOut 'reinstalled: agentmesh 9.0.1 was already installed' -Env @{} -InstallDir $dir -Before $null -After { ((& (Join-Path $dir 'agentmesh.exe') version) -eq '9.0.1') -and (@(Get-UserPathEntries | Where-Object { $_ -eq $dir }).Count -eq 1) } -WantNotOut 'upgraded'
    Invoke-Case -Name 'pin-older-over-newer' -WantExit 0 -WantOut 'upgraded from 9.0.1: restart every harness session' -Env @{ 'AGENTMESH_VERSION' = 'v9.0.0' } -InstallDir $dir -Before $null -After { (& (Join-Path $dir 'agentmesh.exe') version) -eq '9.0.0' } -WantNotOut 'reinstalled'
    $script:Running = $null
    Invoke-Case 'upgrade-while-running' 0 'upgraded from 9.0.0: restart' @{} $dir { $script:Running = Start-Process -FilePath (Join-Path $dir 'agentmesh.exe') -ArgumentList 'sleep' -PassThru @Hidden } {
        ((& (Join-Path $dir 'agentmesh.exe') version) -eq '9.0.1') -and (@(Get-ChildItem -LiteralPath $dir -Filter 'agentmesh.exe.old-*').Count -eq 1)
    }
    if ($script:Running) { Stop-Process -Id $script:Running.Id -Force; Start-Sleep -Milliseconds 500 }
    Invoke-Case 'leftover-old-cleaned' 0 'reinstalled: agentmesh 9.0.1 was already installed' @{} $dir $null { @(Get-ChildItem -LiteralPath $dir -Filter 'agentmesh.exe.old-*').Count -eq 0 }
    $dirBroken = Join-Path $Work 'bin-broken-old'
    Invoke-Case -Name 'upgrade-over-binary-that-does-not-run' -WantExit 0 -WantOut 'upgraded: restart every harness session' -Env @{} -InstallDir $dirBroken -Before {
        New-Item -ItemType Directory -Force -Path $dirBroken | Out-Null
        Set-Content -LiteralPath (Join-Path $dirBroken 'agentmesh.exe') -Value 'this is not an executable'
    } -After { ((& (Join-Path $dirBroken 'agentmesh.exe') version) -eq '9.0.1') -and (@(Get-ChildItem -LiteralPath $dirBroken -Filter 'agentmesh.exe.old-*').Count -eq 0) } -WantNotOut 'upgraded from'
    # Two installers racing into a fresh directory. The environment is set
    # around both launches and put back at once: without it they would
    # install from github.com into the real install directory. Each child's
    # stdout and stderr go to files, printed when the case fails (windows.yml
    # run 37710180972 lost the exit-1 child's message).
    function Test-Concurrent([string]$Name, [string]$Dir, [string[]]$InstallerArgs, [string]$Exe) {
        $saved = Set-EnvMap @{ 'AGENTMESH_BASE_URL' = "$Base/valid"; 'AGENTMESH_INSTALL_DIR' = $Dir; 'AGENTMESH_VERSION' = ''; 'AGENTMESH_SKIP_SIGNATURE' = ''; 'AGENTMESH_TEST_OSARCH' = '' }
        $logs = @(
            @{ Out = (Join-Path $Work "$Name-1.out"); Err = (Join-Path $Work "$Name-1.err") },
            @{ Out = (Join-Path $Work "$Name-2.out"); Err = (Join-Path $Work "$Name-2.err") }
        )
        try {
            $childArgs = @('-NoProfile', '-ExecutionPolicy', 'Bypass', '-File', (Quote-Arg (Join-Path $Fx 'install.ps1'))) + $InstallerArgs
            $c1 = Start-Process -FilePath $HostExe -ArgumentList $childArgs -PassThru -RedirectStandardOutput $logs[0].Out -RedirectStandardError $logs[0].Err @Hidden
            $c2 = Start-Process -FilePath $HostExe -ArgumentList $childArgs -PassThru -RedirectStandardOutput $logs[1].Out -RedirectStandardError $logs[1].Err @Hidden
            # Read Handle now: a redirected Start-Process child otherwise reports an
            # empty ExitCode after it exits (windows.yml run 37723169379).
            $null = $c1.Handle; $null = $c2.Handle
        } finally { Restore-EnvMap $saved }
        $done1 = $c1.WaitForExit(120000); $done2 = $c2.WaitForExit(120000)
        if (-not ($done1 -and $done2)) { foreach ($c in $c1, $c2) { if (-not $c.HasExited) { Stop-Process -Id $c.Id -Force -ErrorAction SilentlyContinue } } }
        $served = $null
        if (Test-Path -LiteralPath (Join-Path $Dir $Exe)) { $served = "$(& (Join-Path $Dir $Exe) version)" }
        $ok = $done1 -and $done2 -and ($c1.ExitCode -eq 0) -and ($c2.ExitCode -eq 0) -and ($served -eq '9.0.1')
        Assert $Name $ok
        if (-not $ok) {
            Write-Host "    finished=$done1/$done2 exit codes: $(if ($done1) { $c1.ExitCode }) and $(if ($done2) { $c2.ExitCode }); served version: '$served' (want 9.0.1)"
            Write-Host "    $Dir holds: $((@(Get-ChildItem -LiteralPath $Dir -ErrorAction SilentlyContinue | ForEach-Object { $_.Name })) -join ', ')"
            foreach ($log in $logs) {
                foreach ($f in $log.Out, $log.Err) {
                    Write-Host "    --- $(Split-Path -Leaf $f)"
                    if (Test-Path -LiteralPath $f) { Get-Content -LiteralPath $f | ForEach-Object { Write-Host "    $_" } }
                }
            }
        }
    }
    Test-Concurrent 'concurrent' (Join-Path $Work 'bin3') @() 'agentmesh.exe'
    # The same race for -McpOnly (the sh side's mcponly-concurrent).
    Test-Concurrent 'mcponly-concurrent' (Join-Path $Work 'bin-mcp-race') @('-McpOnly') 'agentmesh-mcponly.exe'
    Invoke-Case 'failed-run-leaves-no-temp' 1 'checksum mismatch' @{ 'AGENTMESH_BASE_URL' = "$Base/tampered-zip" } $dir $null { @(Get-ChildItem ([IO.Path]::GetTempPath()) -Filter 'agentmesh-install-*' -Directory).Count -eq 0 }

    # Refusals and paths install.ps1 has beyond the plan.
    Invoke-Case 'version-suffix' 1 'version must look like vX.Y.Z' @{ 'AGENTMESH_VERSION' = 'v9.0.0-rc1' } $dir $null $null
    Invoke-Case 'version-newline' 1 'a value containing a newline' @{ 'AGENTMESH_VERSION' = "v9.0.0`n" } $dir $null $null
    # Arguments: none or exactly -McpOnly. Anything else, repeated or extra
    # included, dies with the usage text before anything is downloaded.
    $usagePs = 'usage: install.ps1 [-McpOnly]; configure it with AGENTMESH_VERSION, AGENTMESH_INSTALL_DIR, AGENTMESH_BASE_URL, AGENTMESH_SKIP_SIGNATURE'
    $dirArgs = Join-Path $Work 'bin-args'
    Invoke-Case 'positional-argument' 1 $usagePs @{} $dirArgs $null { -not (Test-Path -LiteralPath $dirArgs) } 'file' 'install.ps1' @('v9.0.0')
    Invoke-Case 'bad-argument' 1 $usagePs @{} $dirArgs $null { -not (Test-Path -LiteralPath $dirArgs) } 'file' 'install.ps1' @('-Bogus')
    Invoke-Case 'bad-argument-double-dash' 1 $usagePs @{} $dirArgs $null { -not (Test-Path -LiteralPath $dirArgs) } 'file' 'install.ps1' @('--mcp-only')
    Invoke-Case 'bad-argument-repeated' 1 $usagePs @{} $dirArgs $null { -not (Test-Path -LiteralPath $dirArgs) } 'file' 'install.ps1' @('-McpOnly', '-McpOnly')
    Invoke-Case 'bad-argument-extra' 1 $usagePs @{} $dirArgs $null { -not (Test-Path -LiteralPath $dirArgs) } 'file' 'install.ps1' @('-McpOnly', 'x')
    Invoke-Case 'bad-argument-extra-first' 1 $usagePs @{} $dirArgs $null { -not (Test-Path -LiteralPath $dirArgs) } 'file' 'install.ps1' @('x', '-McpOnly')
    Invoke-Case 'bad-argument-scriptblock' 1 $usagePs @{} $dirArgs $null { -not (Test-Path -LiteralPath $dirArgs) } 'scriptblock' 'install.ps1' @('-Bogus')

    # The MCP-only client: -McpOnly installs agentmesh-mcponly.exe into the
    # same directory as agentmesh.exe and leaves agentmesh.exe alone.
    $mcpDir = Join-Path $Work 'bin-mcp'
    Invoke-Case -Name 'mcponly-install' -WantExit 0 -WantOut 'installed agentmesh-mcponly 9.0.1 to' -Env @{} -InstallDir $mcpDir -Before $null -After {
        ((& (Join-Path $mcpDir 'agentmesh-mcponly.exe') version) -eq '9.0.1') -and -not (Test-Path -LiteralPath (Join-Path $mcpDir 'agentmesh.exe')) -and ((Get-UserPathEntries) -contains $mcpDir)
    } -Mode 'file' -ScriptName 'install.ps1' -ScriptArgs @('-McpOnly') -WantNotOut 'next: agentmesh install'
    Invoke-Case -Name 'mcponly-prints-next-step' -WantExit 0 -WantOut 'next: agentmesh-mcponly help (connect this agent to an agentmesh server)' -Env @{} -InstallDir $mcpDir -Before $null -After $null -Mode 'file' -ScriptName 'install.ps1' -ScriptArgs @('-McpOnly')
    Invoke-Case -Name 'mcponly-rerun' -WantExit 0 -WantOut 'reinstalled: agentmesh-mcponly 9.0.1 was already installed' -Env @{} -InstallDir $mcpDir -Before $null -After {
        (@(Get-UserPathEntries | Where-Object { $_ -eq $mcpDir }).Count -eq 1) -and (@(Get-ChildItem -LiteralPath $mcpDir -Filter 'agentmesh-mcponly.exe.old-*').Count -eq 0)
    } -Mode 'file' -ScriptName 'install.ps1' -ScriptArgs @('-McpOnly') -WantNotOut 'upgraded'
    Invoke-Case -Name 'mcponly-lowercase-flag' -WantExit 0 -WantOut 'installed agentmesh-mcponly 9.0.1 to' -Env @{} -InstallDir (Join-Path $Work 'bin-mcp2') -Before $null -After {
        (& (Join-Path (Join-Path $Work 'bin-mcp2') 'agentmesh-mcponly.exe') version) -eq '9.0.1'
    } -Mode 'file' -ScriptName 'install.ps1' -ScriptArgs @('-mcponly')
    Invoke-Case -Name 'mcponly-pinned-version' -WantExit 0 -WantOut 'installed agentmesh-mcponly 9.0.0 to' -Env @{ 'AGENTMESH_VERSION' = 'v9.0.0' } -InstallDir (Join-Path $Work 'bin-mcp3') -Before $null -After $null -Mode 'file' -ScriptName 'install.ps1' -ScriptArgs @('-McpOnly')
    # The documented piped form with an argument:
    # & ([scriptblock]::Create((irm .../install.ps1))) -McpOnly
    $mcpSb = Join-Path $Work 'bin-mcp-sb'
    Invoke-Case -Name 'mcponly-scriptblock' -WantExit 0 -WantOut 'installed agentmesh-mcponly 9.0.1 to' -Env @{} -InstallDir $mcpSb -Before $null -After {
        ((& (Join-Path $mcpSb 'agentmesh-mcponly.exe') version) -eq '9.0.1') -and -not (Test-Path -LiteralPath (Join-Path $mcpSb 'agentmesh.exe'))
    } -Mode 'scriptblock' -ScriptName 'install.ps1' -ScriptArgs @('-McpOnly')
    Invoke-Case -Name 'scriptblock-without-argument-installs-full' -WantExit 0 -WantOut 'installed agentmesh 9.0.1 to' -Env @{} -InstallDir (Join-Path $Work 'bin-sb-full') -Before $null -After {
        (Test-Path -LiteralPath (Join-Path (Join-Path $Work 'bin-sb-full') 'agentmesh.exe')) -and -not (Test-Path -LiteralPath (Join-Path (Join-Path $Work 'bin-sb-full') 'agentmesh-mcponly.exe'))
    } -Mode 'scriptblock' -ScriptName 'install.ps1'
    # Upgrading agentmesh-mcponly.exe while it runs, beside a full install: the
    # running file is renamed aside; agentmesh.exe (byte for byte) and a planted
    # agentmesh.exe.old-1234abcd are untouched.
    $besideDir = Join-Path $Work 'bin-beside'
    $script:BesideHash = $null; $script:BesideRunning = $null
    Invoke-Case -Name 'mcponly-upgrade-beside-full' -WantExit 0 -WantOut 'upgraded from 9.0.0: restart' -Env @{} -InstallDir $besideDir -Before {
        New-Item -ItemType Directory -Force -Path $besideDir | Out-Null
        New-Stub '1.0.0' (Join-Path $besideDir 'agentmesh.exe')
        Set-Content -LiteralPath (Join-Path $besideDir 'agentmesh.exe.old-1234abcd') -Value 'planted'
        New-Stub '9.0.0' (Join-Path $besideDir 'agentmesh-mcponly.exe')
        $script:BesideHash = (Get-FileHash -Algorithm SHA256 -LiteralPath (Join-Path $besideDir 'agentmesh.exe')).Hash
        $script:BesideRunning = Start-Process -FilePath (Join-Path $besideDir 'agentmesh-mcponly.exe') -ArgumentList 'sleep' -PassThru @Hidden
    } -After {
        ((& (Join-Path $besideDir 'agentmesh-mcponly.exe') version) -eq '9.0.1') -and
        (@(Get-ChildItem -LiteralPath $besideDir -Filter 'agentmesh-mcponly.exe.old-*').Count -eq 1) -and
        ((Get-FileHash -Algorithm SHA256 -LiteralPath (Join-Path $besideDir 'agentmesh.exe')).Hash -eq $script:BesideHash) -and
        (Test-Path -LiteralPath (Join-Path $besideDir 'agentmesh.exe.old-1234abcd')) -and
        ((Get-Content -LiteralPath (Join-Path $besideDir 'agentmesh.exe.old-1234abcd')) -eq 'planted')
    } -Mode 'file' -ScriptName 'install.ps1' -ScriptArgs @('-McpOnly')
    if ($script:BesideRunning) { Stop-Process -Id $script:BesideRunning.Id -Force -ErrorAction SilentlyContinue; Start-Sleep -Milliseconds 500 }
    # The full installer, in turn, sweeps only agentmesh.exe.old-*: a planted,
    # non-running agentmesh-mcponly.exe.old-deadbeef and agentmesh-mcponly.exe
    # itself survive it (the case plants its own; it depends on no other case).
    $fullDir = Join-Path $Work 'bin-full-beside'
    $script:McpBeforeHash = $null
    Invoke-Case -Name 'full-install-leaves-mcponly-alone' -WantExit 0 -WantOut 'upgraded from 1.0.0: restart' -Env @{} -InstallDir $fullDir -Before {
        New-Item -ItemType Directory -Force -Path $fullDir | Out-Null
        New-Stub '1.0.0' (Join-Path $fullDir 'agentmesh.exe')
        New-Stub '9.0.0' (Join-Path $fullDir 'agentmesh-mcponly.exe')
        Set-Content -LiteralPath (Join-Path $fullDir 'agentmesh-mcponly.exe.old-deadbeef') -Value 'planted'
        Set-Content -LiteralPath (Join-Path $fullDir 'agentmesh.exe.old-1234abcd') -Value 'planted'
        $script:McpBeforeHash = (Get-FileHash -Algorithm SHA256 -LiteralPath (Join-Path $fullDir 'agentmesh-mcponly.exe')).Hash
    } -After {
        ((& (Join-Path $fullDir 'agentmesh.exe') version) -eq '9.0.1') -and
        ((Get-FileHash -Algorithm SHA256 -LiteralPath (Join-Path $fullDir 'agentmesh-mcponly.exe')).Hash -eq $script:McpBeforeHash) -and
        (Test-Path -LiteralPath (Join-Path $fullDir 'agentmesh-mcponly.exe.old-deadbeef')) -and
        (-not (Test-Path -LiteralPath (Join-Path $fullDir 'agentmesh.exe.old-1234abcd')))
    }
    # And -McpOnly sweeps its own stale leftovers, not the full binary's.
    $sweepDir = Join-Path $Work 'bin-mcp-sweep'
    Invoke-Case -Name 'mcponly-sweeps-own-old-only' -WantExit 0 -WantOut 'upgraded from 9.0.0: restart' -Env @{} -InstallDir $sweepDir -Before {
        New-Item -ItemType Directory -Force -Path $sweepDir | Out-Null
        New-Stub '9.0.0' (Join-Path $sweepDir 'agentmesh-mcponly.exe')
        Set-Content -LiteralPath (Join-Path $sweepDir 'agentmesh-mcponly.exe.old-cafe0001') -Value 'stale'
        Set-Content -LiteralPath (Join-Path $sweepDir 'agentmesh.exe.old-1234abcd') -Value 'planted'
    } -After {
        ((& (Join-Path $sweepDir 'agentmesh-mcponly.exe') version) -eq '9.0.1') -and
        (@(Get-ChildItem -LiteralPath $sweepDir -Filter 'agentmesh-mcponly.exe.old-*').Count -eq 0) -and
        (Test-Path -LiteralPath (Join-Path $sweepDir 'agentmesh.exe.old-1234abcd'))
    } -Mode 'file' -ScriptName 'install.ps1' -ScriptArgs @('-McpOnly')
    Invoke-Case -Name 'mcponly-tampered-zip' -WantExit 1 -WantOut 'checksum mismatch for agentmesh-mcponly-v9.0.1-windows-' -Env @{ 'AGENTMESH_BASE_URL' = "$Base/tampered-zip" } -InstallDir $dir -Before $null -After $null -Mode 'file' -ScriptName 'install.ps1' -ScriptArgs @('-McpOnly')
    Invoke-Case -Name 'mcponly-sums-missing-entry' -WantExit 1 -WantOut 'SHA256SUMS has no entry for agentmesh-mcponly-v9.0.1-windows-' -Env @{ 'AGENTMESH_BASE_URL' = "$Base/missing-entry" } -InstallDir $dir -Before $null -After $null -Mode 'file' -ScriptName 'install.ps1' -ScriptArgs @('-McpOnly')
    Invoke-Case -Name 'mcponly-without-windows-build' -WantExit 1 -WantOut 'release v9.0.1 has no Windows build: agentmesh-mcponly-v9.0.1-windows-' -Env @{ 'AGENTMESH_BASE_URL' = "$Base/no-windows-build" } -InstallDir $dir -Before $null -After $null -Mode 'file' -ScriptName 'install.ps1' -ScriptArgs @('-McpOnly') -WantNotOut 'download failed'
    Invoke-Case -Name 'mcponly-binary-does-not-run' -WantExit 1 -WantOut 'agentmesh-mcponly.exe does not run' -Env @{ 'AGENTMESH_BASE_URL' = "$Base/broken-exe" } -InstallDir (Join-Path $Work 'bin-mcp-broken') -Before $null -After { -not (Test-Path -LiteralPath (Join-Path (Join-Path $Work 'bin-mcp-broken') 'agentmesh-mcponly.exe')) } -Mode 'file' -ScriptName 'install.ps1' -ScriptArgs @('-McpOnly')
    Invoke-Case -Name 'mcponly-install-path-is-directory' -WantExit 1 -WantOut 'agentmesh-mcponly.exe is a directory' -Env @{} -InstallDir (Join-Path $Work 'dirbin-mcp') -Before { New-Item -ItemType Directory -Force -Path (Join-Path (Join-Path $Work 'dirbin-mcp') 'agentmesh-mcponly.exe') | Out-Null } -After $null -Mode 'file' -ScriptName 'install.ps1' -ScriptArgs @('-McpOnly')
    Invoke-Case -Name 'mcponly-failed-run-leaves-no-temp' -WantExit 1 -WantOut 'checksum mismatch' -Env @{ 'AGENTMESH_BASE_URL' = "$Base/tampered-zip" } -InstallDir $dir -Before $null -After { @(Get-ChildItem ([IO.Path]::GetTempPath()) -Filter 'agentmesh-install-*' -Directory).Count -eq 0 } -Mode 'file' -ScriptName 'install.ps1' -ScriptArgs @('-McpOnly')
    Invoke-Case 'placeholder-key' 1 'no embedded release key' @{} $dir $null $null 'file' 'install-placeholder.ps1'
    Invoke-Case 'install-path-is-directory' 1 'agentmesh.exe is a directory' @{} (Join-Path $Work 'dirbin') { New-Item -ItemType Directory -Force -Path (Join-Path (Join-Path $Work 'dirbin') 'agentmesh.exe') | Out-Null } $null
    Invoke-Case 'trailing-backslash-installs' 0 'installed agentmesh 9.0.1 to' @{} "$Work\bin4\\\" $null {
        (Test-Path -LiteralPath (Join-Path (Join-Path $Work 'bin4') 'agentmesh.exe')) -and ((Get-UserPathEntries) -contains (Join-Path $Work 'bin4'))
    }
    Invoke-Case 'trailing-slash-installs' 0 'installed agentmesh 9.0.1 to' @{} "$Work\bin5/" $null {
        (Test-Path -LiteralPath (Join-Path (Join-Path $Work 'bin5') 'agentmesh.exe')) -and ((Get-UserPathEntries) -contains (Join-Path $Work 'bin5'))
    }
    Invoke-Case 'empty-localappdata' 1 'LocalAppData is not set' @{ 'LocalAppData' = '' } '' $null $null
    Invoke-Case 'unwritable-install-dir' 1 'cannot write to' @{} (Join-Path (Join-Path $Work 'afile') 'sub') { [IO.File]::WriteAllText((Join-Path $Work 'afile'), 'x') } $null
    Invoke-Case 'iex-plain' 0 'installed agentmesh 9.0.1' @{} (Join-Path $Work 'bin6') $null { (& (Join-Path (Join-Path $Work 'bin6') 'agentmesh.exe') version) -eq '9.0.1' } 'iex'
    Invoke-Case 'iex-dot-block' 0 'installed agentmesh 9.0.1' @{} (Join-Path $Work 'bin7') $null { (& (Join-Path (Join-Path $Work 'bin7') 'agentmesh.exe') version) -eq '9.0.1' } 'iex-dot'
    Invoke-Case 'iex-refusal-throws' 7 'THROWN: agentmesh install: version must look like vX.Y.Z' @{ 'AGENTMESH_VERSION' = '9.0.0' } $dir $null $null 'iex-catch'
    Invoke-Case 'version-check-reports-binary' 0 ('installed agentmesh 9.0.1 to ' + (Join-Path (Join-Path $Work 'bin8') 'agentmesh.exe')) @{} (Join-Path $Work 'bin8') $null $null
    Invoke-Case 'version-check-binary-does-not-run' 1 'agentmesh.exe does not run' @{ 'AGENTMESH_BASE_URL' = "$Base/broken-exe" } (Join-Path $Work 'bin9') $null $null
    Invoke-Case 'openssl-fails-to-run' 1 'signature check of SHA256SUMS failed' $fake3Path $dir $null $null
    Invoke-Case 'base-url-trailing-slash' 0 'installed agentmesh 9.0.1' @{ 'AGENTMESH_BASE_URL' = "$Base/valid/" } $dir $null $null

    # PSReadLine 3.0 defines a lookalike System.Runtime.InteropServices.
    # RuntimeInformation (no OSArchitecture) that wins in an interactive
    # Windows PowerShell 5.1 session, so install.ps1 must not name that type.
    # The CI hosts resolve it to mscorlib's and cannot reproduce the shadow.
    $ps1 = Get-Content -LiteralPath (Join-Path $RepoRoot 'install.ps1') -Raw
    Assert 'no-runtimeinformation-type' (-not $ps1.Contains('[System.Runtime.InteropServices.RuntimeInformation]'))

    $kb = Test-KeyBlock
    Assert "key-block$(if ($kb) { ": $kb" })" ($null -eq $kb)
}

function Invoke-Main {
    try {
        if ($SelfTest) { Invoke-SelfTest } else {
            Build-Fixture
            Start-Server
            Invoke-Cases
        }
    } catch {
        $script:Fail++
        Write-Host "FAIL harness error: $($_.Exception.Message)"
        Write-Host $_.ScriptStackTrace
    } finally { Cleanup }
    Write-Host "test-install.ps1 ($($PSVersionTable.PSVersion)): $script:Pass passed, $script:Fail failed"
    if ($script:Fail -ne 0) { exit 1 }
}

if ($MyInvocation.InvocationName -ne '.') { Invoke-Main }
