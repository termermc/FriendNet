#!/usr/bin/env pwsh

$ErrorActionPreference = 'Stop'

if (-not (Get-Command go -CommandType Application -ErrorAction Ignore)) {
    Write-Error -Message 'go was not found on PATH. Install Go and try again.' -ErrorAction Continue
    exit 1
}

# Run from the repository root no matter where the script was invoked from.
Set-Location -LiteralPath $PSScriptRoot

# @args splats every argument through unchanged, quoting-safe.
& go run build.go @args
exit $LASTEXITCODE
