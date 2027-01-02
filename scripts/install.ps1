#Requires -Version 5.1
# Install the latest jms-cli GitHub release on Windows (amd64).
#
# The release binary is installed as "jms.exe", with "jumpserver.exe" as a copy
# of it. Elevated installs go to %ProgramFiles%\jms; other users install into
# %LOCALAPPDATA%\Programs\jms. This script never edits PATH.
& {
    Set-StrictMode -Version Latest
    $ErrorActionPreference = 'Stop'

    $repo = 'GCS-ZHN/jms-cli'
    $githubBase = "https://github.com/$repo"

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

    function Get-LatestReleaseTag {
        try {
            Add-Type -AssemblyName System.Net.Http -ErrorAction Stop
        } catch {
            # PowerShell 7 already provides the HttpClient types.
        }
        $handler = [System.Net.Http.HttpClientHandler]::new()
        $handler.AllowAutoRedirect = $false
        $client = [System.Net.Http.HttpClient]::new($handler)
        $request = $null
        $response = $null
        $status = 0
        $location = $null
        try {
            try {
                $request = [System.Net.Http.HttpRequestMessage]::new(
                    [System.Net.Http.HttpMethod]::Head,
                    "$githubBase/releases/latest")
                $request.Headers.UserAgent.ParseAdd('jms-installer')
                $response = $client.SendAsync($request).GetAwaiter().GetResult()
            } catch {
                Fail "could not determine the latest release from GitHub ($($_.Exception.Message))"
            }
            $status = [int]$response.StatusCode
            if ($status -ge 300 -and $status -lt 400) {
                $location = $response.Headers.Location
            }
        } finally {
            if ($null -ne $response) { $response.Dispose() }
            if ($null -ne $request) { $request.Dispose() }
            $client.Dispose()
            $handler.Dispose()
        }
        if ($status -lt 300 -or $status -ge 400) {
            Fail "could not determine the latest release from GitHub (HTTP $status)"
        }
        if ($null -eq $location) {
            Fail 'could not determine the latest release tag from GitHub'
        }
        if (-not $location.IsAbsoluteUri) {
            $location = [Uri]::new([Uri]"$githubBase/releases/latest", $location)
        }
        $tag = $location.AbsolutePath.TrimEnd([char]'/').Split('/')[-1]
        $tag = [Uri]::UnescapeDataString($tag)
        if ($tag -notmatch '^v[0-9][0-9A-Za-z.+-]*$') {
            Fail 'could not determine the latest release tag from GitHub'
        }
        return $tag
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

            $tag = Get-LatestReleaseTag
            $version = $tag.Substring(1)
            $asset = "jms-cli_${version}_windows_amd64.zip"
            $releaseUrl = "$githubBase/releases/download/$tag"
            Write-Host "Downloading jms-cli $version (windows/amd64)..."

            $tmpdir = Join-Path ([System.IO.Path]::GetTempPath()) ('jms-install.' + ([Guid]::NewGuid()).ToString('N'))
            try {
                New-Item -ItemType Directory -Path $tmpdir -ErrorAction Stop | Out-Null
            } catch {
                Fail "could not create a temporary directory ($($_.Exception.Message))"
            }
            try {
                $archive = Join-Path $tmpdir $asset
                $checksums = Join-Path $tmpdir 'checksums.txt'
                Save-ReleaseFile -Uri "$releaseUrl/$asset" -OutFile $archive -Label $asset
                Save-ReleaseFile -Uri "$releaseUrl/checksums.txt" -OutFile $checksums -Label 'checksums.txt'

                $expected = $null
                foreach ($line in [System.IO.File]::ReadAllLines($checksums)) {
                    $parts = $line.Trim() -split '\s+'
                    if ($parts.Count -ge 2 -and $parts[1].TrimStart([char]'*') -ceq $asset) {
                        $expected = $parts[0].ToLowerInvariant()
                        break
                    }
                }
                if ([string]::IsNullOrEmpty($expected)) {
                    Fail "no checksum found for $asset in checksums.txt"
                }
                if ($expected -notmatch '^[0-9a-f]{64}$') {
                    Fail "invalid checksum for $asset in checksums.txt"
                }
                $actual = (Get-FileHash -LiteralPath $archive -Algorithm SHA256 -ErrorAction Stop).Hash.ToLowerInvariant()
                if ($actual -ne $expected) {
                    Fail "SHA256 checksum mismatch for $asset"
                }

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
                        Fail "could not extract jms.exe from $asset ($($_.Exception.Message))"
                    }
                    $entry = $zip.GetEntry('jms.exe')
                    if ($null -eq $entry) {
                        Fail "jms.exe not found in $asset"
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
                if (-not (Test-Path -LiteralPath $extracted -PathType Leaf)) {
                    Fail "jms.exe not found in $asset"
                }

                try {
                    New-Item -ItemType Directory -Path $binDir -Force -ErrorAction Stop | Out-Null
                } catch {
                    Fail "could not create $binDir ($($_.Exception.Message))"
                }
                $jmsPath = Join-Path $binDir 'jms.exe'
                $aliasPath = Join-Path $binDir 'jumpserver.exe'
                try {
                    Copy-Item -LiteralPath $extracted -Destination $jmsPath -Force -ErrorAction Stop
                } catch {
                    Fail "could not install jms.exe to $binDir ($($_.Exception.Message))"
                }
                try {
                    Copy-Item -LiteralPath $extracted -Destination $aliasPath -Force -ErrorAction Stop
                } catch {
                    Fail "could not create jumpserver.exe in $binDir ($($_.Exception.Message))"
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
