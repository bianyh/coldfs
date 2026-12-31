# Install only in the disposable hosted Windows job.
$ErrorActionPreference = "Stop"
if ($env:GITHUB_ACTIONS -ne "true" -or $env:COLDFS_TEST_ENVIRONMENT -ne "github-hosted") {
    throw "This installer is for disposable GitHub-hosted runners only."
}
$Msi = Join-Path $env:RUNNER_TEMP "winfsp-2.2.26323.msi"
$Url = "https://github.com/winfsp/winfsp/releases/download/v2.2/winfsp-2.2.26323.msi"
Invoke-WebRequest -Uri $Url -OutFile $Msi -MaximumRetryCount 3 -RetryIntervalSec 3
if ((Get-FileHash -Path $Msi -Algorithm SHA256).Hash -ne "36ce01f9eedbbe6842b7fb4bedc79d7d4f71983e8aceb6877b46a07b331c7e19") {
    throw "Unexpected WinFsp MSI digest."
}
$Signature = Get-AuthenticodeSignature -FilePath $Msi
if ($Signature.Status -ne "Valid") { throw "Invalid WinFsp signature $($Signature.Status)" }
Write-Output $Signature.SignerCertificate.Subject
$Install = Start-Process -FilePath "msiexec.exe" -ArgumentList "/i `"$Msi`" /qn /norestart ADDLOCAL=ALL" -Wait -PassThru
if ($Install.ExitCode -ne 0) { throw "WinFsp MSI returned $($Install.ExitCode)" }
$Headers = Join-Path ${env:ProgramFiles(x86)} "WinFsp\inc\fuse"
if (-not (Test-Path -LiteralPath (Join-Path $Headers "fuse.h"))) { throw "Missing WinFsp SDK" }
Add-Content -LiteralPath $env:GITHUB_ENV -Value "CPATH=$Headers"
