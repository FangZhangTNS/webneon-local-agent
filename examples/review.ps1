param([string]$RequestId)
$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $false
$exe = $env:WLA_EXE ?? 'wla'
function Invoke-Wla {
    $raw = & $exe --contract v1 --non-interactive @args
    $code = $LASTEXITCODE
    if (!$raw) { throw 'Missing WLA response. Query the saved request ID.' }
    $doc = $raw | ConvertFrom-Json
    if ($code -ne 0 -or !$doc.ok) {
        [Console]::Error.WriteLine("$($doc.error.code) $($doc.error.nextAction)")
        if ($code -eq 0) { exit 1 }
        exit $code
    }
    return $doc.data
}

$submit = !$PSBoundParameters.ContainsKey('RequestId')
if ($submit) { $RequestId = [guid]::NewGuid().ToString() }
[Console]::Error.WriteLine("requestId: $RequestId")
if ($submit) {
    $account = ($env:WLA_EXAMPLE_ACCOUNT ?? '').Trim()
    $pin = @()
    if ($account) { $pin = @('--account', $account) }
    $ready = Invoke-Wla doctor --ready --preset review @pin
    if (!$ready.ready -or !$ready.accountId -or !$ready.profileId -or ($account -and $ready.accountId -cne $account)) {
        throw 'Check account readiness'
    }
    $null = Invoke-Wla run --preset review --account $ready.accountId --budget 20m --async --request-id $RequestId 'Read README.md and summarize the setup steps.'
}
$job = Invoke-Wla jobs wait --request-id $RequestId --wait-timeout 2m
if ($job.result.summary) { $job.result.summary } else { $job.result.lastReply }
