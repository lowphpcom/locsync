$ErrorActionPreference = 'Stop'
Set-Location -LiteralPath $PSScriptRoot
$oldOS, $oldArch, $oldCGO = $env:GOOS, $env:GOARCH, $env:CGO_ENABLED
try {
    $env:GOARCH = 'amd64'
    $env:CGO_ENABLED = '0'
    foreach ($target in 'linux','windows') {
        $env:GOOS = $target
        $output = if ($target -eq 'linux') { 'locsync' } else { 'locsync.exe' }
        Write-Host "Building $output ($target/amd64)..."
        & go build -trimpath -buildvcs=false -o $output .
        if ($LASTEXITCODE -ne 0) { throw "go build failed for $output" }
        Write-Host "OK: $PSScriptRoot\$output"
    }
} finally {
    $env:GOOS, $env:GOARCH, $env:CGO_ENABLED = $oldOS, $oldArch, $oldCGO
}
