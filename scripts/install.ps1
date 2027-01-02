#Requires -Version 5.1
# Install the latest signed jms-cli release on Windows (amd64).
#
# The release manifest and executable are verified with a pinned ECDSA P-384
# key before anything is installed. JMS_RELEASE_BASE may name an HTTPS mirror
# that serves the same release layout as the official GitHub repository.
#
# The release binary is installed as "jms.exe", with "jumpserver.exe" as a copy
# of it. Elevated installs go to %ProgramFiles%\jms; other users install into
# %LOCALAPPDATA%\Programs\jms. This script never edits PATH.
& {
    Set-StrictMode -Version Latest
    $ErrorActionPreference = 'Stop'

    $defaultReleaseBase = 'https://github.com/GCS-ZHN/jms-cli'
    $trustedKeys = @{
        '1172d7579eae52b86640bf2728b3aec2' = 'RUNLMzAAAAB5ZCCZQ1ITvWsrb69eCl3Gul7f8Zefo6BWPxpBKpgQ/MUFouryYA6p+m1uE9uclFb+51adutCbdEcatcycEBvoniMbgwkYLEX7BYhOmmUkVbMcl2L6tZBhd3ViBNTJApw='
    }

    function Fail([string]$Message) {
        throw "jms installer: error: $Message"
    }

    function Write-Note([string]$Message) {
        if ($Host.Name -eq 'ConsoleHost') {
            [Console]::Error.WriteLine($Message)
        } else {
            Write-Host $Message
        }
    }

    function Test-Administrator {
        $identity = [Security.Principal.WindowsIdentity]::GetCurrent()
        $principal = [Security.Principal.WindowsPrincipal]::new($identity)
        return $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
    }

    function Save-ReleaseFile([string]$Uri, [string]$OutFile, [string]$Label) {
        $previousProgress = $ProgressPreference
        $ProgressPreference = 'SilentlyContinue'
        try {
            if ($PSVersionTable.PSVersion.Major -lt 6) {
                Invoke-WebRequest -Uri $Uri -OutFile $OutFile -UseBasicParsing -ErrorAction Stop
            } else {
                Invoke-WebRequest -Uri $Uri -OutFile $OutFile -ErrorAction Stop
            }
        } catch {
            Fail "could not download $Label ($($_.Exception.Message))"
        } finally {
            $ProgressPreference = $previousProgress
        }
    }

    function Get-ReleaseOrigin {
        $base = $defaultReleaseBase
        if (-not [string]::IsNullOrWhiteSpace($env:JMS_RELEASE_BASE)) {
            $base = $env:JMS_RELEASE_BASE.Trim()
        }
        try {
            $uri = [Uri]$base
        } catch {
            Fail 'JMS_RELEASE_BASE must be an HTTPS release origin'
        }
        if (-not $uri.IsAbsoluteUri -or $uri.Scheme -ne 'https' -or [string]::IsNullOrEmpty($uri.Host) -or
            -not [string]::IsNullOrEmpty($uri.UserInfo) -or -not [string]::IsNullOrEmpty($uri.Query) -or
            -not [string]::IsNullOrEmpty($uri.Fragment)) {
            Fail 'JMS_RELEASE_BASE must be an HTTPS release origin without credentials, query or fragment'
        }
        return $base.TrimEnd([char]'/')
    }

    Add-Type -AssemblyName System.Core -ErrorAction Stop
    Add-Type -TypeDefinition @'
using System;
using System.Security.Cryptography;

public static class JmsReleaseVerifier
{
    public static bool Verify(byte[] data, byte[] der, string blobBase64)
    {
        byte[] rs = DerToP1363(der, 48);
        byte[] blob = Convert.FromBase64String(blobBase64);
        using (CngKey cng = CngKey.Import(blob, CngKeyBlobFormat.EccPublicBlob))
        using (ECDsaCng ecdsa = new ECDsaCng(cng))
        {
            return ecdsa.VerifyData(data, rs, HashAlgorithmName.SHA384);
        }
    }

    private static int ReadLength(byte[] data, ref int offset)
    {
        if (offset >= data.Length) throw new CryptographicException("truncated DER length");
        byte first = data[offset++];
        if (first < 0x80) return first;
        int count = first & 0x7f;
        if (count == 0 || count > 2 || offset + count > data.Length)
            throw new CryptographicException("unsupported DER length");
        int value = 0;
        for (int i = 0; i < count; i++) value = (value << 8) | data[offset++];
        if (value < 0x80) throw new CryptographicException("non-minimal DER length");
        return value;
    }

    private static void CopyInteger(byte[] der, int offset, int length, byte[] destination, int destinationOffset)
    {
        if (length <= 0) throw new CryptographicException("empty DER integer");
        int start = offset;
        if ((der[start] & 0x80) != 0)
            throw new CryptographicException("negative DER integer");
        if (length > 1 && der[start] == 0)
        {
            if ((der[start + 1] & 0x80) == 0)
                throw new CryptographicException("non-minimal DER integer");
            start++;
            length--;
        }
        if (length == 1 && der[start] == 0)
            throw new CryptographicException("zero ECDSA scalar");
        if (length > 48)
            throw new CryptographicException("DER integer is not a positive P-384 scalar");
        Buffer.BlockCopy(der, start, destination, destinationOffset + (48 - length), length);
    }

    private static byte[] DerToP1363(byte[] der, int size)
    {
        if (der == null || der.Length < 8 || der.Length > 256 || der[0] != 0x30)
            throw new CryptographicException("invalid ECDSA signature sequence");
        int offset = 1;
        int sequenceLength = ReadLength(der, ref offset);
        if (offset + sequenceLength != der.Length)
            throw new CryptographicException("ECDSA signature length mismatch");
        if (offset >= der.Length || der[offset++] != 0x02)
            throw new CryptographicException("missing ECDSA r integer");
        int rLength = ReadLength(der, ref offset);
        if (offset + rLength > der.Length) throw new CryptographicException("truncated ECDSA r");
        int rOffset = offset;
        offset += rLength;
        if (offset >= der.Length || der[offset++] != 0x02)
            throw new CryptographicException("missing ECDSA s integer");
        int sLength = ReadLength(der, ref offset);
        if (offset + sLength != der.Length) throw new CryptographicException("trailing ECDSA signature data");
        byte[] result = new byte[2 * size];
        CopyInteger(der, rOffset, rLength, result, 0);
        CopyInteger(der, offset, sLength, result, size);
        return result;
    }
}
'@

    function Invoke-JmsInstall {
        if ([System.Environment]::OSVersion.Platform -ne [System.PlatformID]::Win32NT) {
            Fail 'unsupported operating system (supported: Windows)'
        }

        $architecture = [Environment]::GetEnvironmentVariable('PROCESSOR_ARCHITECTURE')
        if ($architecture -eq 'x86') {
            $architecture64 = [Environment]::GetEnvironmentVariable('PROCESSOR_ARCHITEW6432')
            if (-not [string]::IsNullOrEmpty($architecture64)) {
                $architecture = $architecture64
            }
        }
        if ($architecture -ne 'AMD64') {
            if ([string]::IsNullOrEmpty($architecture)) { $architecture = 'unknown' }
            Fail "unsupported architecture '$architecture' (supported: amd64)"
        }

        if (Test-Administrator) {
            $installRoot = [Environment]::GetEnvironmentVariable('ProgramFiles')
            if ([string]::IsNullOrEmpty($installRoot)) {
                Fail 'ProgramFiles is not set'
            }
            $binDir = Join-Path $installRoot 'jms'
        } else {
            $installRoot = [Environment]::GetEnvironmentVariable('LocalAppData')
            if ([string]::IsNullOrEmpty($installRoot)) {
                Fail 'LOCALAPPDATA is not set'
            }
            $binDir = Join-Path (Join-Path $installRoot 'Programs') 'jms'
        }

        $previousSecurityProtocol = [Net.ServicePointManager]::SecurityProtocol
        try {
            try {
                [Net.ServicePointManager]::SecurityProtocol = $previousSecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
            } catch {
                # Leave the process default in place when TLS 1.2 cannot be selected.
            }

            $releaseBase = Get-ReleaseOrigin
            $tmpdir = Join-Path ([System.IO.Path]::GetTempPath()) ('jms-install.' + ([Guid]::NewGuid()).ToString('N'))
            try {
                New-Item -ItemType Directory -Path $tmpdir -ErrorAction Stop | Out-Null
            } catch {
                Fail "could not create a temporary directory ($($_.Exception.Message))"
            }
            try {
                $manifestPath = Join-Path $tmpdir 'release.manifest'
                Save-ReleaseFile -Uri "$releaseBase/releases/latest/download/release.manifest" -OutFile $manifestPath -Label 'the signed release manifest'
                $manifestBytes = [System.IO.File]::ReadAllBytes($manifestPath)

                $verified = $false
                foreach ($keyId in $trustedKeys.Keys) {
                    $sigPath = Join-Path $tmpdir "release.manifest.$keyId.sig"
                    $download = $true
                    try {
                        Save-ReleaseFile -Uri "$releaseBase/releases/latest/download/release.manifest.$keyId.sig" -OutFile $sigPath -Label 'release signature'
                    } catch {
                        $download = $false
                    }
                    if ($download) {
                        $sigBytes = [System.IO.File]::ReadAllBytes($sigPath)
                        try {
                            if ([JmsReleaseVerifier]::Verify($manifestBytes, $sigBytes, $trustedKeys[$keyId])) {
                                $verified = $true
                                break
                            }
                        } catch {
                            # A malformed signature from one trusted key does not
                            # prevent another trusted signature from succeeding.
                        }
                    }
                }
                if (-not $verified) { Fail 'release manifest signature is missing or invalid' }

                $text = [System.Text.Encoding]::UTF8.GetString($manifestBytes)
                if (-not $text.EndsWith("`n") -or $text.Contains("`r")) {
                    Fail 'malformed or non-canonical release manifest'
                }
                $lines = $text.Substring(0, $text.Length - 1).Split("`n")
                if ($lines.Count -lt 7 -or $lines[0] -cne 'format 1' -or
                    $lines[1] -cne 'product jms-cli' -or
                    ($lines[2] -cne 'channel stable' -and $lines[2] -cne 'channel prerelease') -or
                    -not ($lines[3].StartsWith('tag ')) -or -not ($lines[4].StartsWith('version ')) -or
                    -not ($lines[5].StartsWith('commit '))) {
                    Fail 'malformed release manifest header'
                }
                $channel = $lines[2].Substring(8)
                $tag = $lines[3].Substring(4)
                $version = $lines[4].Substring(8)
                $commit = $lines[5].Substring(7)
                if ($channel -cne 'stable') { Fail 'the installer only accepts stable releases' }
                if ($tag -cne "v$version") { Fail 'release tag and version do not match' }
                if ($version -cnotmatch '^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$') {
                    Fail 'invalid release version'
                }
                if ($commit -cnotmatch '^[0-9a-f]{40}$') { Fail 'invalid release commit' }

                $selected = $null
                $seenPlatforms = @{}
                for ($i = 6; $i -lt $lines.Count; $i++) {
                    $fields = $lines[$i].Split(' ')
                    if ($fields.Count -ne 9 -or $fields[0] -cne 'asset') {
                        Fail 'malformed release asset entry'
                    }
                    foreach ($field in $fields) {
                        if (-not ($field -cmatch '^[A-Za-z0-9._+-]+$')) {
                            Fail 'invalid field in release asset entry'
                        }
                    }
                    $platform = "$($fields[1])/$($fields[2])"
                    if ($seenPlatforms.ContainsKey($platform)) { Fail "duplicate release asset for $platform" }
                    $seenPlatforms[$platform] = $true
                    if ($fields[1] -ceq 'windows' -and $fields[2] -ceq 'amd64') { $selected = $fields }
                }
                if ($null -eq $selected) { Fail 'release manifest has no asset for windows/amd64' }
                $asset = "jms-cli_${version}_windows_amd64.zip"
                if ($selected[3] -cne $asset -or $selected[6] -cne 'jms.exe') {
                    Fail 'unexpected archive or executable name in release manifest'
                }
                if ($selected[4] -cnotmatch '^[0-9]+$' -or $selected[7] -cnotmatch '^[0-9]+$') {
                    Fail 'invalid size in release manifest'
                }
                $archiveSize = [int64]$selected[4]
                $binarySize = [int64]$selected[7]
                if ($archiveSize -le 0 -or $binarySize -le 0 -or $archiveSize -gt 1073741824 -or
                    $binarySize -gt 1073741824) {
                    Fail 'invalid artifact size in release manifest'
                }
                if ($selected[5] -cnotmatch '^[0-9a-f]{64}$' -or $selected[8] -cnotmatch '^[0-9a-f]{64}$') {
                    Fail 'invalid SHA-256 in release manifest'
                }

                Write-Host "Downloading jms-cli $version (windows/amd64)..."
                $archive = Join-Path $tmpdir $asset
                Save-ReleaseFile -Uri "$releaseBase/releases/download/$tag/$asset" -OutFile $archive -Label $asset
                $archiveInfo = Get-Item -LiteralPath $archive -ErrorAction Stop
                if ($archiveInfo.Length -ne $archiveSize) { Fail "archive size mismatch for $asset" }
                $actual = (Get-FileHash -LiteralPath $archive -Algorithm SHA256 -ErrorAction Stop).Hash.ToLowerInvariant()
                if ($actual -cne $selected[5]) { Fail "archive SHA-256 mismatch for $asset" }

                try {
                    Add-Type -AssemblyName System.IO.Compression.FileSystem -ErrorAction Stop
                } catch {
                    # PowerShell 7 already provides the ZipFile types.
                }
                $zip = $null
                try {
                    try {
                        $zip = [System.IO.Compression.ZipFile]::OpenRead($archive)
                    } catch {
                        Fail "could not open $asset ($($_.Exception.Message))"
                    }
                    $entry = $null
                    foreach ($candidate in $zip.Entries) {
                        if ($candidate.FullName -ceq 'jms.exe') {
                            if ($null -ne $entry) { Fail 'duplicate jms.exe in archive' }
                            $entry = $candidate
                        }
                    }
                    if ($null -eq $entry) { Fail 'jms.exe not found in archive' }
                    if (($entry.ExternalAttributes -band 0xF0000000) -eq 0xA0000000) {
                        Fail 'jms.exe in archive is a symbolic link'
                    }
                    $extracted = Join-Path $tmpdir 'jms.exe'
                    try {
                        [System.IO.Compression.ZipFileExtensions]::ExtractToFile($entry, $extracted, $false)
                    } catch {
                        Fail "could not extract jms.exe from $asset ($($_.Exception.Message))"
                    }
                } finally {
                    if ($null -ne $zip) { $zip.Dispose() }
                }
                $binaryInfo = Get-Item -LiteralPath $extracted -ErrorAction Stop
                if ($binaryInfo.Length -ne $binarySize) { Fail "executable size mismatch for $asset" }
                $actual = (Get-FileHash -LiteralPath $extracted -Algorithm SHA256 -ErrorAction Stop).Hash.ToLowerInvariant()
                if ($actual -cne $selected[8]) { Fail "executable SHA-256 mismatch for $asset" }

                try {
                    New-Item -ItemType Directory -Path $binDir -Force -ErrorAction Stop | Out-Null
                } catch {
                    Fail "could not create $binDir ($($_.Exception.Message))"
                }
                $jmsPath = Join-Path $binDir 'jms.exe'
                $aliasPath = Join-Path $binDir 'jumpserver.exe'
                $receiptPath = Join-Path $binDir 'jms-install.receipt'
                $suffix = ([Guid]::NewGuid()).ToString('N')
                $jmsStage = Join-Path $binDir ".jms-new-$suffix.exe"
                $aliasStage = Join-Path $binDir ".jms-new-$suffix.alias.exe"
                $receiptStage = Join-Path $binDir ".jms-receipt-$suffix.tmp"
                try {
                    Copy-Item -LiteralPath $extracted -Destination $jmsStage -ErrorAction Stop
                    Copy-Item -LiteralPath $extracted -Destination $aliasStage -ErrorAction Stop
                    Move-Item -LiteralPath $jmsStage -Destination $jmsPath -Force -ErrorAction Stop
                    Move-Item -LiteralPath $aliasStage -Destination $aliasPath -Force -ErrorAction Stop
                    [System.IO.File]::WriteAllText($receiptStage,
                        "jms-install 1`nbinary jms.exe`nalias jumpserver.exe`n",
                        [System.Text.UTF8Encoding]::new($false))
                    Move-Item -LiteralPath $receiptStage -Destination $receiptPath -Force -ErrorAction Stop
                } catch {
                    Fail "could not install jms.exe into $binDir ($($_.Exception.Message))"
                } finally {
                    Remove-Item -LiteralPath $jmsStage -Force -ErrorAction SilentlyContinue
                    Remove-Item -LiteralPath $aliasStage -Force -ErrorAction SilentlyContinue
                    Remove-Item -LiteralPath $receiptStage -Force -ErrorAction SilentlyContinue
                }

                Write-Host "Installed jms-cli $version to $jmsPath"
                Write-Host "Created alias $aliasPath (copy of jms.exe)"

                $pathValue = [Environment]::GetEnvironmentVariable('Path')
                $inPath = $false
                if (-not [string]::IsNullOrEmpty($pathValue)) {
                    $normalizedBinDir = $binDir.TrimEnd([char]'\')
                    foreach ($pathEntry in $pathValue.Split(';')) {
                        $candidate = $pathEntry.Trim().Trim([char]'"').TrimEnd([char]'\')
                        if ($candidate -ieq $normalizedBinDir) {
                            $inPath = $true
                            break
                        }
                    }
                }
                if (-not $inPath) {
                    Write-Note ''
                    Write-Note "Note: $binDir is not in your PATH, so jms and jumpserver are not directly runnable."
                    Write-Note 'Add it to your user PATH yourself (the installer does not edit it), then open a new terminal:'
                    $escapedBinDir = $binDir.Replace("'", "''")
                    Write-Note "  [Environment]::SetEnvironmentVariable('Path', ([Environment]::GetEnvironmentVariable('Path', 'User') + ';$escapedBinDir').Trim(';'), 'User')"
                }
            } finally {
                Remove-Item -LiteralPath $tmpdir -Recurse -Force -ErrorAction SilentlyContinue
            }
        } finally {
            try {
                [Net.ServicePointManager]::SecurityProtocol = $previousSecurityProtocol
            } catch {
                # Ignore restore failures on hosts where the setting is unsupported.
            }
        }
    }

    Invoke-JmsInstall
}
