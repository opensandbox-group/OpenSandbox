param(
    [Parameter(Mandatory = $true)][uri]$BaseUrl,
    [Parameter(Mandatory = $true)][string]$OutputDirectory
)

$ErrorActionPreference = 'Stop'
if ($BaseUrl.Scheme -notin @('http', 'https') -or $BaseUrl.UserInfo) {
    throw 'BaseUrl must be an HTTP(S) URL without credentials.'
}
$collectionPath = Join-Path $PSScriptRoot 'read-only.postman_collection.json'
$outputPath = [System.IO.Path]::GetFullPath($OutputDirectory)
New-Item -ItemType Directory -Force -Path $outputPath | Out-Null
$reportPath = Join-Path $outputPath 'postman-read-only.newman.json'
$previousTlsOverride = $env:NODE_TLS_REJECT_UNAUTHORIZED
try {
    Remove-Item Env:NODE_TLS_REJECT_UNAUTHORIZED -ErrorAction SilentlyContinue
    & npx.cmd --yes --package=newman@6.2.1 newman run $collectionPath `
        --env-var ('baseUrl=' + $BaseUrl.AbsoluteUri.TrimEnd('/')) `
        --timeout-request 8000 --reporters cli,json --reporter-json-export $reportPath
    $runnerExitCode = $LASTEXITCODE
}
finally {
    if ($null -ne $previousTlsOverride) {
        $env:NODE_TLS_REJECT_UNAUTHORIZED = $previousTlsOverride
    }
}
exit $runnerExitCode
