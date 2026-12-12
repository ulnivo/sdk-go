<#
.SYNOPSIS
  Refreshes spec/ from the backend repository (public SDK routes only).
.EXAMPLE
  .\scripts\sync-spec.ps1 -Backend D:\path\to\backend-repo
#>
param([Parameter(Mandatory = $true)][string]$Backend)
$ErrorActionPreference = "Stop"
Set-Location (Split-Path -Parent $PSScriptRoot)
go run ./scripts/specsync -src (Join-Path $Backend "spec")
if ($LASTEXITCODE -ne 0) { throw "specsync failed" }
go test ./...
