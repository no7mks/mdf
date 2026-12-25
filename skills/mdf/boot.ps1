# MDF v4 thin entry bootstrapper (PowerShell 5.1 & 7+).
$MdfVersion = '__MDF_VERSION__'
$MdfChecksumsSha256 = '__MDF_CHECKSUMS_SHA256__'

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

$script:WorkTmp = $null
$script:StageDir = $null

function Fail-Mdf {
    param([string]$Code, [string]$Message)
    Cleanup-Tmp
    [Console]::Error.WriteLine("mdf: [$Code] $Message")
    exit 1
}

function Cleanup-Tmp {
    if ($script:WorkTmp -and (Test-Path -LiteralPath $script:WorkTmp)) {
        Remove-Item -LiteralPath $script:WorkTmp -Recurse -Force -ErrorAction SilentlyContinue
    }
    if ($script:StageDir -and (Test-Path -LiteralPath $script:StageDir)) {
        Remove-Item -LiteralPath $script:StageDir -Recurse -Force -ErrorAction SilentlyContinue
    }
}

function Test-LowerHexLen {
    param([string]$Value, [int]$Length)
    if ($null -eq $Value -or $Value.Length -ne $Length) { return $false }
    return $Value -cmatch ('^[0-9a-f]{' + $Length + '}$')
}

function Parse-StrictSemVer {
    param([string]$Raw)
    if ([string]::IsNullOrEmpty($Raw)) { return $null }
    $s = if ($Raw.StartsWith('v', [System.StringComparison]::Ordinal)) { $Raw.Substring(1) } else { $Raw }
    if ([string]::IsNullOrEmpty($s) -or $s.Contains('+')) { return $null }
    $core = $s
    $pre = $null
    $dash = $s.IndexOf('-')
    if ($dash -ge 0) {
        $core = $s.Substring(0, $dash)
        $pre = $s.Substring($dash + 1)
        if ([string]::IsNullOrEmpty($pre)) { return $null }
    }
    $parts = $core.Split('.')
    if ($parts.Length -ne 3) { return $null }
    foreach ($p in $parts) {
        if ($p -cnotmatch '^(0|[1-9][0-9]*)$') { return $null }
    }
    if ($null -ne $pre) {
        foreach ($id in $pre.Split('.')) {
            if ([string]::IsNullOrEmpty($id) -or $id -cnotmatch '^[0-9A-Za-z-]+$') { return $null }
            if ($id -cmatch '^[0-9]+$' -and $id.Length -gt 1 -and $id.StartsWith('0')) { return $null }
        }
    }
    return 'v' + $s
}

function Test-IsRegularNonSymlink {
    param([string]$Path)
    if (-not (Test-Path -LiteralPath $Path)) { return $false }
    $item = Get-Item -LiteralPath $Path -Force -ErrorAction SilentlyContinue
    if ($null -eq $item) { return $false }
    if ($item.PSIsContainer) { return $false }
    if (($item.Attributes -band [System.IO.FileAttributes]::ReparsePoint) -ne 0) { return $false }
    return $true
}

function Parse-YamlScalar {
    param([string]$Raw)
    $v = $Raw.Trim()
    if ([string]::IsNullOrEmpty($v) -or $v.StartsWith('#')) { return $null }
    if ($v.StartsWith('"')) {
        $end = $v.IndexOf('"', 1)
        if ($end -lt 1) { return $null }
        $tail = $v.Substring($end + 1).Trim()
        if ($tail -ne '' -and -not $tail.StartsWith('#')) { return $null }
        return $v.Substring(1, $end - 1)
    }
    if ($v.StartsWith("'")) {
        $end = $v.IndexOf("'", 1)
        if ($end -lt 1) { return $null }
        $tail = $v.Substring($end + 1).Trim()
        if ($tail -ne '' -and -not $tail.StartsWith('#')) { return $null }
        return $v.Substring(1, $end - 1)
    }
    $v = [regex]::Replace($v, '[ \t]+#.*$', '').Trim()
    if ([string]::IsNullOrEmpty($v)) { return $null }
    return $v
}

function Parse-AssignLiteral {
    param([string]$Raw)
    $v = $Raw.Trim()
    if ([string]::IsNullOrEmpty($v)) { return $null }
    $val = $null
    if ($v.StartsWith('"')) {
        $end = $v.IndexOf('"', 1)
        if ($end -lt 1) { return $null }
        $tail = $v.Substring($end + 1).Trim()
        if ($tail -ne '' -and -not $tail.StartsWith('#')) { return $null }
        $val = $v.Substring(1, $end - 1)
    } elseif ($v.StartsWith("'")) {
        $end = $v.IndexOf("'", 1)
        if ($end -lt 1) { return $null }
        $tail = $v.Substring($end + 1).Trim()
        if ($tail -ne '' -and -not $tail.StartsWith('#')) { return $null }
        $val = $v.Substring(1, $end - 1)
    } else {
        $val = [regex]::Replace($v, '[ \t]+#.*$', '').Trim()
        if ([string]::IsNullOrEmpty($val) -or $val -match '[\s"'']') { return $null }
    }
    if ($val.Contains('$') -or $val.Contains('`')) { return $null }
    return $val
}

function Get-HostPlatform {
    $goos = $null
    $isWin = $false
    try {
        $rt = [System.Runtime.InteropServices.RuntimeInformation]
        if ($rt::IsOSPlatform([System.Runtime.InteropServices.OSPlatform]::Windows)) {
            $goos = 'windows'; $isWin = $true
        } elseif ($rt::IsOSPlatform([System.Runtime.InteropServices.OSPlatform]::OSX)) {
            $goos = 'darwin'
        } elseif ($rt::IsOSPlatform([System.Runtime.InteropServices.OSPlatform]::Linux)) {
            $goos = 'linux'
        }
    } catch {
        if ([System.Environment]::OSVersion.Platform -eq [System.PlatformID]::Win32NT) {
            $goos = 'windows'; $isWin = $true
        }
    }
    if (-not $goos) {
        Fail-Mdf 'ERR_DIST_UNSUPPORTED_PLATFORM' 'unsupported operating system'
    }

    $goarch = $null
    try {
        $archStr = [System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString().ToLowerInvariant()
        if ($archStr -eq 'x64') { $goarch = 'amd64' }
        elseif ($archStr -eq 'arm64') { $goarch = 'arm64' }
    } catch {}
    if (-not $goarch -or $isWin) {
        $wow = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
        if ($wow) {
            switch ($wow.ToUpperInvariant()) {
                'AMD64' { if (-not $goarch) { $goarch = 'amd64' } }
                'ARM64' { $goarch = 'arm64' }
            }
        }
    }
    if (-not $goarch) {
        Fail-Mdf 'ERR_DIST_UNSUPPORTED_PLATFORM' 'unsupported CPU architecture'
    }
    return @{ GOOS = $goos; GOARCH = $goarch; IsWin = $isWin }
}

function Resolve-CacheRoot {
    param([bool]$IsWin)
    if ($env:MDF_CACHE_HOME -and $env:MDF_CACHE_HOME.Trim() -ne '') {
        return $env:MDF_CACHE_HOME.Trim()
    }
    if ($env:XDG_CACHE_HOME -and $env:XDG_CACHE_HOME.Trim() -ne '') {
        return (Join-Path $env:XDG_CACHE_HOME.Trim() 'mdf')
    }
    if ($IsWin -and $env:LOCALAPPDATA -and $env:LOCALAPPDATA.Trim() -ne '') {
        return (Join-Path $env:LOCALAPPDATA.Trim() 'mdf')
    }
    $homeDir = if ($env:HOME -and $env:HOME.Trim() -ne '') { $env:HOME.Trim() } else { [System.Environment]::GetFolderPath('UserProfile') }
    if (-not $homeDir) {
        Fail-Mdf 'ERR_INTERNAL' 'cannot resolve user home directory for MDF cache root'
    }
    return (Join-Path (Join-Path $homeDir '.cache') 'mdf')
}

function Get-JsonProp {
    param([object]$Obj, [string]$Name)
    $prop = $Obj.PSObject.Properties[$Name]
    if ($null -eq $prop) { return $null }
    return $prop.Value
}

function Inspect-Slot {
    param(
        [string]$SlotDir,
        [string]$Track,
        [string]$CanonVer,
        [string]$ChecksumsSha256,
        [string]$Goos,
        [string]$Goarch,
        [string]$BinName
    )
    if (-not (Test-Path -LiteralPath $SlotDir)) { return 'missing' }
    $dirItem = Get-Item -LiteralPath $SlotDir -Force -ErrorAction SilentlyContinue
    if ($null -eq $dirItem -or -not $dirItem.PSIsContainer -or (($dirItem.Attributes -band [System.IO.FileAttributes]::ReparsePoint) -ne 0)) {
        return 'obstructed'
    }
    $readyPath = Join-Path $SlotDir '.ready'
    if (-not (Test-IsRegularNonSymlink $readyPath)) { return 'obstructed' }
    try {
        $raw = [System.IO.File]::ReadAllText($readyPath)
        if (-not $raw.TrimStart().StartsWith('{')) { return 'obstructed' }
        $marker = $raw | ConvertFrom-Json
    } catch {
        return 'obstructed'
    }
    if ($null -eq $marker -or $marker -isnot [System.Management.Automation.PSCustomObject]) { return 'obstructed' }
    $schemaVer = Get-JsonProp $marker 'schema_version'
    if (-not (($schemaVer -is [int] -or $schemaVer -is [long]) -and $schemaVer -eq 1)) { return 'obstructed' }
    $pinSum = Get-JsonProp $marker 'pin_checksums_sha256'
    if ($pinSum -isnot [string] -or [string]::IsNullOrEmpty($pinSum)) { return 'obstructed' }
    if ($pinSum -cne $ChecksumsSha256) { return 'collision' }
    $mTrack = Get-JsonProp $marker 'track'
    $mVer = Get-JsonProp $marker 'version'
    $mGoos = Get-JsonProp $marker 'goos'
    $mGoarch = Get-JsonProp $marker 'goarch'
    $mBin = Get-JsonProp $marker 'binary_sha256'
    $mSkill = Get-JsonProp $marker 'skill_md_sha256'
    $mYaml = Get-JsonProp $marker 'openai_yaml_sha256'
    if ($mTrack -isnot [string] -or $mTrack -cne $Track -or
        $mVer -isnot [string] -or $mVer -cne $CanonVer -or
        $mGoos -isnot [string] -or $mGoos -cne $Goos -or
        $mGoarch -isnot [string] -or $mGoarch -cne $Goarch -or
        $mBin -isnot [string] -or -not (Test-LowerHexLen $mBin 64) -or
        $mSkill -isnot [string] -or -not (Test-LowerHexLen $mSkill 64) -or
        $mYaml -isnot [string] -or -not (Test-LowerHexLen $mYaml 64)) {
        return 'obstructed'
    }
    $binPath = Join-Path $SlotDir $BinName
    $skillPath = Join-Path (Join-Path $SlotDir 'skill') 'SKILL.md'
    $yamlPath = Join-Path (Join-Path (Join-Path $SlotDir 'skill') 'agents') 'openai.yaml'
    foreach ($p in @($binPath, $skillPath, $yamlPath)) {
        if (-not (Test-IsRegularNonSymlink $p)) { return 'obstructed' }
        if ((Get-Item -LiteralPath $p -Force).Length -le 0) { return 'obstructed' }
    }
    return 'healthy'
}

function Fetch-Asset {
    param([string]$BaseUrl, [string]$AssetName, [string]$OutFile, [long]$MaxBytes)
    $trimmed = $BaseUrl.TrimEnd('/')
    $fullUrl = "$trimmed/$AssetName"
    if ($trimmed.StartsWith('file://', [System.StringComparison]::OrdinalIgnoreCase)) {
        try {
            $uri = [System.Uri]$fullUrl
            $localPath = $uri.LocalPath
            if (-not (Test-Path -LiteralPath $localPath -PathType Leaf)) {
                Fail-Mdf 'ERR_DIST_FETCH_FAILED' "file asset not found: $localPath"
            }
            $len = (Get-Item -LiteralPath $localPath).Length
            if ($len -gt $MaxBytes) {
                Fail-Mdf 'ERR_DIST_FETCH_FAILED' "asset $AssetName exceeds size limit ($len bytes)"
            }
            [System.IO.File]::Copy($localPath, $OutFile, $true)
        } catch {
            Fail-Mdf 'ERR_DIST_FETCH_FAILED' "failed to read $fullUrl : $($_.Exception.Message)"
        }
        return
    }
    try {
        Invoke-WebRequest -UseBasicParsing -Uri $fullUrl -OutFile $OutFile | Out-Null
    } catch {
        Fail-Mdf 'ERR_DIST_FETCH_FAILED' "failed to fetch $fullUrl : $($_.Exception.Message)"
    }
    if (-not (Test-Path -LiteralPath $OutFile -PathType Leaf)) {
        Fail-Mdf 'ERR_DIST_FETCH_FAILED' "missing downloaded asset $AssetName"
    }
    $len = (Get-Item -LiteralPath $OutFile).Length
    if ($len -le 0 -or $len -gt $MaxBytes) {
        Fail-Mdf 'ERR_DIST_FETCH_FAILED' "downloaded asset $AssetName size out of bounds ($len bytes)"
    }
}

$origPwd = (Get-Location).ProviderPath
$scriptPath = $MyInvocation.MyCommand.Path
if (-not (Test-IsRegularNonSymlink $scriptPath)) {
    Fail-Mdf 'ERR_PIN_MISMATCH' 'boot.ps1 must be a regular non-symlink file'
}
$scriptDir = Split-Path -Parent $scriptPath
$repoRoot = [System.IO.Path]::GetFullPath((Join-Path $scriptDir '..\..\..'))
$cfgPath = Join-Path (Join-Path $repoRoot '.mdf') 'config.yaml'
$shPath = Join-Path (Join-Path (Join-Path (Join-Path $repoRoot '.agents') 'skills') 'mdf') 'boot.sh'

# 1. Self-scan boot.ps1 for unique top-header anchors (case-insensitive).
$psLines = [System.IO.File]::ReadAllText($scriptPath).Replace("`r`n", "`n").Split("`n")
$psInHeader = $true
$psVerCount = 0
$psSumCount = 0
$psVer = $null
$psSum = $null
foreach ($rawLine in $psLines) {
    $t = $rawLine.Trim()
    if ($t -eq '' -or $t.StartsWith('#')) { continue }
    if ($psInHeader) {
        if ($t -imatch '^\$MdfVersion\s*=(?!=)(.*)$') {
            $psVerCount++
            $psVer = Parse-AssignLiteral $Matches[1]
            if ($null -eq $psVer) { Fail-Mdf 'ERR_PIN_MISMATCH' 'invalid $MdfVersion anchor in boot.ps1' }
            continue
        }
        if ($t -imatch '^\$MdfChecksumsSha256\s*=(?!=)(.*)$') {
            $psSumCount++
            $psSum = Parse-AssignLiteral $Matches[1]
            if ($null -eq $psSum) { Fail-Mdf 'ERR_PIN_MISMATCH' 'invalid $MdfChecksumsSha256 anchor in boot.ps1' }
            continue
        }
        $psInHeader = $false
    }
    if ($t -imatch '\$MdfVersion\s*=(?!=)' -or $t -imatch '\$MdfChecksumsSha256\s*=(?!=)') {
        Fail-Mdf 'ERR_PIN_MISMATCH' 'duplicate or out-of-header pin assignment in boot.ps1'
    }
}
if ($psVerCount -ne 1 -or $psSumCount -ne 1 -or $psVer -cne $MdfVersion -or $psSum -cne $MdfChecksumsSha256) {
    Fail-Mdf 'ERR_PIN_MISMATCH' 'boot.ps1 pin anchors are missing, duplicated, or invalid'
}

# 2. Verify .mdf/config.yaml top-level unique pin keys.
if (-not (Test-IsRegularNonSymlink $cfgPath)) {
    Fail-Mdf 'ERR_PIN_MISMATCH' '.mdf/config.yaml is missing or not a regular file'
}
$cfgLines = [System.IO.File]::ReadAllText($cfgPath).Replace("`r`n", "`n").Split("`n")
$cfgVerCount = 0
$cfgSumCount = 0
$cfgVer = $null
$cfgSum = $null
foreach ($rawLine in $cfgLines) {
    if ($rawLine -eq '' -or $rawLine.StartsWith('#')) { continue }
    if ($rawLine -cmatch '^[ \t]+(mdf_version|mdf_checksums_sha256):') {
        Fail-Mdf 'ERR_PIN_MISMATCH' 'indented pin key in .mdf/config.yaml is forbidden'
    }
    if ($rawLine.StartsWith('mdf_version:', [System.StringComparison]::Ordinal)) {
        $cfgVerCount++
        $cfgVer = Parse-YamlScalar $rawLine.Substring('mdf_version:'.Length)
        if ($null -eq $cfgVer) { Fail-Mdf 'ERR_PIN_MISMATCH' 'invalid mdf_version in .mdf/config.yaml' }
    } elseif ($rawLine.StartsWith('mdf_checksums_sha256:', [System.StringComparison]::Ordinal)) {
        $cfgSumCount++
        $cfgSum = Parse-YamlScalar $rawLine.Substring('mdf_checksums_sha256:'.Length)
        if ($null -eq $cfgSum) { Fail-Mdf 'ERR_PIN_MISMATCH' 'invalid mdf_checksums_sha256 in .mdf/config.yaml' }
    }
}
if ($cfgVerCount -ne 1 -or $cfgSumCount -ne 1 -or $cfgVer -cne $MdfVersion -or $cfgSum -cne $MdfChecksumsSha256) {
    Fail-Mdf 'ERR_PIN_MISMATCH' 'boot.ps1 pin does not match .mdf/config.yaml'
}

# 3. Verify boot.sh symmetric anchors.
if (-not (Test-IsRegularNonSymlink $shPath)) {
    Fail-Mdf 'ERR_PIN_MISMATCH' 'boot.sh is missing or not a regular file'
}
$shLines = [System.IO.File]::ReadAllText($shPath).Replace("`r`n", "`n").Split("`n")
$shInHeader = $true
$shVerCount = 0
$shSumCount = 0
$shVer = $null
$shSum = $null
foreach ($rawLine in $shLines) {
    $t = $rawLine.Trim()
    if ($t -eq '' -or $t.StartsWith('#')) { continue }
    if ($shInHeader) {
        if ($t -cmatch '^MDF_VERSION=(.*)$') {
            $shVerCount++
            $shVer = Parse-AssignLiteral $Matches[1]
            if ($null -eq $shVer) { Fail-Mdf 'ERR_PIN_MISMATCH' 'invalid MDF_VERSION anchor in boot.sh' }
            continue
        }
        if ($t -cmatch '^MDF_CHECKSUMS_SHA256=(.*)$') {
            $shSumCount++
            $shSum = Parse-AssignLiteral $Matches[1]
            if ($null -eq $shSum) { Fail-Mdf 'ERR_PIN_MISMATCH' 'invalid MDF_CHECKSUMS_SHA256 anchor in boot.sh' }
            continue
        }
        $shInHeader = $false
    }
    if ($t -cmatch '(^|[\s;&|(])MDF_VERSION=(?!=)' -or $t -cmatch '(^|[\s;&|(])MDF_CHECKSUMS_SHA256=(?!=)') {
        Fail-Mdf 'ERR_PIN_MISMATCH' 'duplicate or out-of-header pin assignment in boot.sh'
    }
}
if ($shVerCount -ne 1 -or $shSumCount -ne 1 -or $shVer -cne $MdfVersion -or $shSum -cne $MdfChecksumsSha256) {
    Fail-Mdf 'ERR_PIN_MISMATCH' 'boot.sh pin does not match .mdf/config.yaml'
}

# 4. Validate strict dual-track pin format.
$track = $null
$canonVer = $null
$slotKey = $null
if (Test-LowerHexLen $MdfVersion 40) {
    if ($MdfChecksumsSha256 -cne ('source:' + $MdfVersion)) {
        Fail-Mdf 'ERR_PIN_MISMATCH' "source-track checksums must equal source:$MdfVersion"
    }
    $track = 'source'
    $canonVer = $MdfVersion
    $slotKey = $MdfVersion
} else {
    $canonVer = Parse-StrictSemVer $MdfVersion
    if ($null -eq $canonVer) {
        Fail-Mdf 'ERR_PIN_MISMATCH' "invalid mdf_version format: $MdfVersion"
    }
    if (-not (Test-LowerHexLen $MdfChecksumsSha256 64)) {
        Fail-Mdf 'ERR_PIN_MISMATCH' 'release-track checksums must be 64 lowercase hex chars'
    }
    $track = 'release'
    $slotKey = $MdfChecksumsSha256.Substring(0, 16)
}

# 5. Prefer installed mdf shim delegation unless disabled or already delegated.
if ($env:MDF_NO_SHIM -ne '1' -and $env:MDF_BOOT_DELEGATED -ne '1') {
    $shim = $null
    if ($env:MDF_SHIM -and $env:MDF_SHIM.Trim() -ne '') {
        if (-not (Test-Path -LiteralPath $env:MDF_SHIM -PathType Leaf)) {
            Fail-Mdf 'ERR_DIST_TOOLCHAIN_MISSING' "MDF_SHIM is not executable: $($env:MDF_SHIM)"
        }
        $shim = $env:MDF_SHIM
    } else {
        $cmd = Get-Command mdf -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1
        if ($cmd) { $shim = $cmd.Source }
    }
    if ($shim -and ([System.IO.Path]::GetFullPath($shim) -ne [System.IO.Path]::GetFullPath($scriptPath))) {
        $env:MDF_BOOT_DELEGATED = '1'
        & $shim __dist exec --repo $repoRoot --version $MdfVersion --checksums-sha256 $MdfChecksumsSha256 -- @args
        exit $LASTEXITCODE
    }
}

# 6. Resolve platform, cache root, and slot directory.
$plat = Get-HostPlatform
$goos = $plat.GOOS
$goarch = $plat.GOARCH
$isWin = $plat.IsWin
$binName = if ($isWin) { 'mdf.exe' } else { 'mdf' }
$cacheRoot = Resolve-CacheRoot $isWin
$slotDir = if ($track -eq 'release') {
    Join-Path (Join-Path (Join-Path (Join-Path $cacheRoot 'versions') $canonVer) "$goos-$goarch") $slotKey
} else {
    Join-Path (Join-Path (Join-Path (Join-Path $cacheRoot 'versions') 'source') "$goos-$goarch") $slotKey
}

# 7. Hot cache check.
$hotState = Inspect-Slot -SlotDir $slotDir -Track $track -CanonVer $canonVer -ChecksumsSha256 $MdfChecksumsSha256 -Goos $goos -Goarch $goarch -BinName $binName
if ($hotState -eq 'collision') {
    Fail-Mdf 'ERR_DIST_CHECKSUM_MISMATCH' "cache slot digest collision at $slotDir"
}
if ($hotState -eq 'healthy') {
    & (Join-Path $slotDir $binName) @args
    exit $LASTEXITCODE
}

# 8. Cold start (zero writes under cacheRoot until verification passes).
$slotParent = Split-Path -Parent $slotDir
$workRoot = [System.IO.Path]::GetTempPath()
$randTag = [System.Guid]::NewGuid().ToString('N').Substring(0, 16)
$script:WorkTmp = Join-Path $workRoot ("mdf-boot-work-$PID-$randTag")
[System.IO.Directory]::CreateDirectory($script:WorkTmp) | Out-Null

$verifiedBin = Join-Path $script:WorkTmp $binName
$wantBinSha = $null

if ($track -eq 'release') {
    $baseUrl = if ($env:MDF_RELEASE_BASE_URL -and $env:MDF_RELEASE_BASE_URL.Trim() -ne '') {
        $env:MDF_RELEASE_BASE_URL.Trim()
    } else {
        "https://github.com/no7mks/mdf/releases/download/$canonVer"
    }
    $sumFile = Join-Path $script:WorkTmp 'checksums.txt'
    Fetch-Asset -BaseUrl $baseUrl -AssetName 'checksums.txt' -OutFile $sumFile -MaxBytes 1048576
    $gotSum = (Get-FileHash -Algorithm SHA256 -LiteralPath $sumFile).Hash.ToLowerInvariant()
    if ($gotSum -cne $MdfChecksumsSha256) {
        Fail-Mdf 'ERR_DIST_CHECKSUM_MISMATCH' "Level 1 checksums.txt sha256 mismatch: got $gotSum, want $MdfChecksumsSha256"
    }
    $sumBytes = [System.IO.File]::ReadAllBytes($sumFile)
    if ($sumBytes.Length -ge 3 -and $sumBytes[0] -eq 0xEF -and $sumBytes[1] -eq 0xBB -and $sumBytes[2] -eq 0xBF) {
        Fail-Mdf 'ERR_DIST_CHECKSUM_MISMATCH' 'checksums.txt must not contain UTF-8 BOM'
    }
    $sumText = [System.Text.Encoding]::UTF8.GetString($sumBytes)
    if ($sumText.Contains("`r")) {
        Fail-Mdf 'ERR_DIST_CHECKSUM_MISMATCH' 'checksums.txt must use LF line endings only'
    }
    $assetName = if ($isWin) { "mdf-$goos-$goarch.exe" } else { "mdf-$goos-$goarch" }
    foreach ($line in $sumText.Split("`n")) {
        if ($line -eq '') { continue }
        if ($line.Length -gt 66 -and $line.Substring(64, 2) -eq '  ' -and $line.Substring(66) -ceq $assetName) {
            $cand = $line.Substring(0, 64)
            if (Test-LowerHexLen $cand 64) {
                $wantBinSha = $cand
                break
            }
        }
    }
    if (-not $wantBinSha) {
        Fail-Mdf 'ERR_DIST_CHECKSUM_MISMATCH' "checksums.txt missing valid entry for $assetName"
    }
    Fetch-Asset -BaseUrl $baseUrl -AssetName $assetName -OutFile $verifiedBin -MaxBytes 268435456
    $gotBinSha = (Get-FileHash -Algorithm SHA256 -LiteralPath $verifiedBin).Hash.ToLowerInvariant()
    if ($gotBinSha -cne $wantBinSha) {
        Fail-Mdf 'ERR_DIST_CHECKSUM_MISMATCH' "Level 2 binary $assetName sha256 mismatch: got $gotBinSha, want $wantBinSha"
    }
} else {
    $goCmd = Get-Command go -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1
    if (-not $goCmd) { Fail-Mdf 'ERR_DIST_TOOLCHAIN_MISSING' 'source track requires go in PATH' }
    $gitCmd = Get-Command git -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1
    if (-not $gitCmd) { Fail-Mdf 'ERR_DIST_TOOLCHAIN_MISSING' 'source track requires git in PATH' }

    $srcRepo = if ($env:MDF_SOURCE_REPO -and $env:MDF_SOURCE_REPO.Trim() -ne '') {
        $env:MDF_SOURCE_REPO.Trim()
    } else {
        'https://github.com/no7mks/mdf.git'
    }
    if ($srcRepo.StartsWith('-')) {
        Fail-Mdf 'ERR_INVALID_USAGE' "invalid MDF_SOURCE_REPO: $srcRepo"
    }
    if (-not [System.IO.Path]::IsPathRooted($srcRepo) -and -not $srcRepo.Contains('://') -and -not ($srcRepo -match '^[^/\\]+:')) {
        $srcRepo = [System.IO.Path]::GetFullPath((Join-Path $origPwd $srcRepo))
    }

    $srcDir = Join-Path $script:WorkTmp 'repo'
    [System.IO.Directory]::CreateDirectory($srcDir) | Out-Null

    $savedGit = @{}
    foreach ($k in @('GIT_DIR','GIT_WORK_TREE','GIT_INDEX_FILE','GIT_OBJECT_DIRECTORY','GIT_ALTERNATE_OBJECT_DIRECTORIES','GIT_COMMON_DIR','GIT_CONFIG_PARAMETERS','GIT_CONFIG_COUNT','GIT_PREFIX','GIT_TERMINAL_PROMPT','GIT_CONFIG_NOSYSTEM','LC_ALL')) {
        $savedGit[$k] = [System.Environment]::GetEnvironmentVariable($k)
        Remove-Item -Path "Env:$k" -ErrorAction SilentlyContinue
    }
    $env:GIT_TERMINAL_PROMPT = '0'
    $env:GIT_CONFIG_NOSYSTEM = '1'
    $env:LC_ALL = 'C'
    $prevEap = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try {
        $initOut = (& $gitCmd.Source -C $srcDir init -q 2>&1 | Out-String).Trim()
        if ($LASTEXITCODE -ne 0) { Fail-Mdf 'ERR_DIST_SOURCE_REV_MISMATCH' "git init failed ($LASTEXITCODE): $initOut" }
        & $gitCmd.Source -C $srcDir fetch --depth=1 --no-tags -- $srcRepo $MdfVersion 2>&1 | Out-Null
        if ($LASTEXITCODE -ne 0) {
            Remove-Item -LiteralPath $srcDir -Recurse -Force -ErrorAction SilentlyContinue
            $cloneOut = (& $gitCmd.Source clone --no-checkout --no-tags -q -- $srcRepo $srcDir 2>&1 | Out-String).Trim()
            if ($LASTEXITCODE -ne 0) { Fail-Mdf 'ERR_DIST_SOURCE_REV_MISMATCH' "unable to fetch $MdfVersion from $srcRepo : $cloneOut" }
        }
        $coOut = (& $gitCmd.Source -C $srcDir checkout --detach --force -q "$MdfVersion^{commit}" 2>&1 | Out-String).Trim()
        if ($LASTEXITCODE -ne 0) { Fail-Mdf 'ERR_DIST_SOURCE_REV_MISMATCH' "git checkout $MdfVersion failed: $coOut" }
        $gotRev = (& $gitCmd.Source -C $srcDir rev-parse --verify 'HEAD^{commit}' 2>$null | Out-String).Trim()
        if ($LASTEXITCODE -ne 0 -or $gotRev -cne $MdfVersion) {
            Fail-Mdf 'ERR_DIST_SOURCE_REV_MISMATCH' "checked-out HEAD '$gotRev' != pinned commit '$MdfVersion'"
        }
        $prevCgo = [System.Environment]::GetEnvironmentVariable('CGO_ENABLED')
        $prevGoos = [System.Environment]::GetEnvironmentVariable('GOOS')
        $prevGoarch = [System.Environment]::GetEnvironmentVariable('GOARCH')
        $env:CGO_ENABLED = '0'; $env:GOOS = $goos; $env:GOARCH = $goarch
        Push-Location -LiteralPath $srcDir
        try {
            $buildOut = (& $goCmd.Source build -trimpath -buildvcs=true -ldflags='-s -w' -o $verifiedBin ./cmd/mdf 2>&1 | Out-String).Trim()
            if ($LASTEXITCODE -ne 0) { Fail-Mdf 'ERR_DIST_BUILD_FAILED' "go build failed for $MdfVersion : $buildOut" }
        } finally {
            Pop-Location
            if ($null -eq $prevCgo) { Remove-Item -Path 'Env:CGO_ENABLED' -ErrorAction SilentlyContinue } else { $env:CGO_ENABLED = $prevCgo }
            if ($null -eq $prevGoos) { Remove-Item -Path 'Env:GOOS' -ErrorAction SilentlyContinue } else { $env:GOOS = $prevGoos }
            if ($null -eq $prevGoarch) { Remove-Item -Path 'Env:GOARCH' -ErrorAction SilentlyContinue } else { $env:GOARCH = $prevGoarch }
        }
    } finally {
        $ErrorActionPreference = $prevEap
        foreach ($k in $savedGit.Keys) {
            if ($null -eq $savedGit[$k]) {
                Remove-Item -Path "Env:$k" -ErrorAction SilentlyContinue
            } else {
                [System.Environment]::SetEnvironmentVariable($k, $savedGit[$k])
            }
        }
    }
}

if (-not $isWin) {
    & chmod 755 $verifiedBin
}

[System.IO.Directory]::CreateDirectory($slotParent) | Out-Null
$script:StageDir = Join-Path $slotParent (".tmp.$PID." + [System.Guid]::NewGuid().ToString('N').Substring(0, 16))
[System.IO.Directory]::CreateDirectory($script:StageDir) | Out-Null
$stageBin = Join-Path $script:StageDir $binName
[System.IO.File]::Copy($verifiedBin, $stageBin, $true)
if (-not $isWin) {
    & chmod 755 $stageBin
}

# Stage skill docs and .ready WITHOUT --publish-to so the child process exits and releases
# image handles on Windows NTFS before Directory::Move.
$stageArgs = @('__dist', 'stage-slot', '--dir', $script:StageDir, '--track', $track, '--version', $canonVer, '--checksums-sha256', $MdfChecksumsSha256, '--goos', $goos, '--goarch', $goarch)
if ($wantBinSha) {
    $stageArgs += @('--binary-sha256', $wantBinSha)
}
& $stageBin @stageArgs
if ($LASTEXITCODE -ne 0) {
    $rc = $LASTEXITCODE
    Cleanup-Tmp
    exit $rc
}

$published = $false
try {
    [System.IO.Directory]::Move($script:StageDir, $slotDir)
    $published = $true
    $script:StageDir = $null
} catch {
    $moveErr = $_.Exception.Message
    $st = Inspect-Slot -SlotDir $slotDir -Track $track -CanonVer $canonVer -ChecksumsSha256 $MdfChecksumsSha256 -Goos $goos -Goarch $goarch -BinName $binName
    if ($st -eq 'healthy') {
        $published = $true
    } elseif ($st -eq 'collision') {
        Fail-Mdf 'ERR_DIST_CHECKSUM_MISMATCH' "cache slot digest collision after move contention at $slotDir"
    } elseif ($st -eq 'obstructed') {
        Fail-Mdf 'ERR_INTERNAL' "cache slot $slotDir obstructed (preserved untouched): $moveErr"
    } else {
        try {
            [System.IO.Directory]::Move($script:StageDir, $slotDir)
            $published = $true
            $script:StageDir = $null
        } catch {
            $st2 = Inspect-Slot -SlotDir $slotDir -Track $track -CanonVer $canonVer -ChecksumsSha256 $MdfChecksumsSha256 -Goos $goos -Goarch $goarch -BinName $binName
            if ($st2 -eq 'healthy') {
                $published = $true
            } elseif ($st2 -eq 'collision') {
                Fail-Mdf 'ERR_DIST_CHECKSUM_MISMATCH' "cache slot digest collision after move retry at $slotDir"
            } else {
                Fail-Mdf 'ERR_INTERNAL' "atomic move into cache slot $slotDir failed: $($_.Exception.Message)"
            }
        }
    }
}

Cleanup-Tmp
& (Join-Path $slotDir $binName) @args
exit $LASTEXITCODE
